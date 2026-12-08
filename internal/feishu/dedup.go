package feishu

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Dedup 提供 msg_id 幂等去重（飞书超时会重推事件，故必须幂等）。
// 内存用定容环形 seen-set（O(1) 判定）+ 互斥锁；可选落盘（JSONL 追加），
// 重启后回填 seen-set，避免重启窗口内重复处理同一条重推消息。
//
// F7：**落盘改异步**——Seen() 只做内存判定即返回（ACK 路径不被磁盘 IO 阻塞），
// 待落盘的 msg_id 进内存队列，由后台 goroutine 批量追加（一次 open/write/close）。
type Dedup struct {
	mu       sync.Mutex
	capacity int
	ring     []string
	head     int
	count    int
	seen     map[string]struct{}

	diskPath string // 空则仅内存
	queue    chan string
	stop     chan struct{}
	wg       sync.WaitGroup
	// qmu 只护 closed 标志（**不可复用 mu**：Seen 持 mu 期间会调 enqueueDisk）。
	qmu    sync.Mutex
	closed bool
}

// NewDedup 建去重器。capacity 为内存记忆容量；diskPath 非空则持久化（异步落盘）。
func NewDedup(capacity int, diskPath string) (*Dedup, error) {
	if capacity <= 0 {
		capacity = 4096
	}
	d := &Dedup{
		capacity: capacity,
		ring:     make([]string, capacity),
		seen:     make(map[string]struct{}, capacity),
		diskPath: diskPath,
	}
	if diskPath != "" {
		if err := d.loadDisk(); err != nil {
			return nil, err
		}
		d.queue = make(chan string, dedupQueueSize)
		d.stop = make(chan struct{})
		d.wg.Add(1)
		go d.diskWriter()
	}
	return d, nil
}

const (
	// dedupQueueSize 待落盘队列容量（满则退回同步落盘，保证不丢）。
	dedupQueueSize = 8192
	// dedupFlushInterval 后台落盘的空闲刷盘间隔（攒不满一批也定期落盘）。
	dedupFlushInterval = 200 * time.Millisecond
)

// Seen 判定 msg_id 是否已见过；首次见返回 false 并登记，重复返回 true。
// 语义：返回 true = 重复（应跳过）；false = 首次（应处理）。
func (d *Dedup) Seen(id string) bool {
	if id == "" {
		return false // 无 msg_id 不阻断（极端场景），交由上层尽力而为
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.seen[id]; ok {
		return true
	}
	d.mark(id)
	if d.diskPath != "" {
		d.enqueueDisk(id)
	}
	return false
}

// enqueueDisk 把待落盘的 msg_id 交给后台批量写（队列满则退回同步落盘，不丢不重）。
func (d *Dedup) enqueueDisk(id string) {
	d.qmu.Lock()
	closed := d.closed
	d.qmu.Unlock()
	if closed {
		return
	}
	select {
	case d.queue <- id:
	default:
		d.appendDisk([]string{id}) // 队列满：退化为同步落盘（罕见）
	}
}

// Close 停止后台落盘并 flush 队列（优雅退出用）。
func (d *Dedup) Close() {
	d.qmu.Lock()
	if d.closed || d.queue == nil {
		d.qmu.Unlock()
		return
	}
	d.closed = true
	d.qmu.Unlock()
	close(d.stop)
	d.wg.Wait()
}

// diskWriter 后台批量落盘：攒一批 msg_id，一次 open/write/close 追加。
func (d *Dedup) diskWriter() {
	defer d.wg.Done()
	batch := make([]string, 0, 64)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		d.appendDisk(batch)
		batch = batch[:0]
	}
	ticker := time.NewTicker(dedupFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case id := <-d.queue:
			batch = append(batch, id)
			if len(batch) >= 64 {
				flush()
			}
		case <-ticker.C:
			flush() // 空闲也刷：保证最终一致（不必等攒满一批）
		case <-d.stop:
			// 退出前把队列里剩余的排空落盘
			for {
				select {
				case id := <-d.queue:
					batch = append(batch, id)
					if len(batch) >= 64 {
						flush()
					}
					continue
				default:
				}
				break
			}
			flush()
			return
		}
	}
}

// mark 在锁内登记（环形驱逐最旧）。
func (d *Dedup) mark(id string) {
	if d.count == d.capacity {
		// 驱逐最旧
		old := d.ring[d.head]
		delete(d.seen, old)
		d.ring[d.head] = id
		d.head = (d.head + 1) % d.capacity
	} else {
		idx := (d.head + d.count) % d.capacity
		d.ring[idx] = id
		d.count++
	}
	d.seen[id] = struct{}{}
}

// Size 当前记忆的 msg_id 数（测试/观测用）。
func (d *Dedup) Size() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.count
}

// ---- 落盘 ----

func (d *Dedup) loadDisk() error {
	f, err := os.Open(d.diskPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec struct {
			MsgID string `json:"msg_id"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.MsgID != "" {
			// 回填不写盘（避免重复追加）
			d.mu.Lock()
			if _, ok := d.seen[rec.MsgID]; !ok {
				d.mark(rec.MsgID)
			}
			d.mu.Unlock()
		}
	}
	return sc.Err()
}

// appendDisk 批量追加 msg_id 到落盘文件（一次 open/write/close）。
func (d *Dedup) appendDisk(ids []string) {
	if len(ids) == 0 {
		return
	}
	if dir := filepath.Dir(d.diskPath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	f, err := os.OpenFile(d.diskPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return // 落盘失败不阻断内存去重
	}
	defer func() { _ = f.Close() }()
	var buf bytes.Buffer
	for _, id := range ids {
		b, _ := json.Marshal(struct {
			MsgID string `json:"msg_id"`
		}{MsgID: id})
		buf.Write(b)
		buf.WriteByte('\n')
	}
	_, _ = f.Write(buf.Bytes())
}
