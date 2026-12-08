package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Yorha9e/qaq-agent/internal/model"
)

func sampleHits() []model.Hit {
	return []model.Hit{{
		ChunkID:  "c_1",
		EntryIDs: []string{"e_1"},
		Text:     "规则: 超时 = 60 秒",
		Sim:      0.9,
		Meta:     model.HitMeta{Status: model.StatusActive, SourceRef: "r.md#~0", Version: 1},
	}}
}

func okHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(model.RetrieveResponse{Hits: sampleHits()})
	}
}

func errHandler(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(model.ErrorBody{Error: model.ErrorDetail{Code: code, Message: "denied"}})
	}
}

func testReq() model.RetrieveRequest {
	return model.RetrieveRequest{
		Query:  "接口超时是多少",
		Filter: model.BuildFilter("proj-alpha", ""),
		K:      5,
	}
}

// TestRetrieveDegradeDecision 表驱动：降级判定（仅传输层故障）+ 快照隔离（身份/问题/TTL）。
func TestRetrieveDegradeDecision(t *testing.T) {
	cases := []struct {
		name         string
		handler      http.HandlerFunc // 正式调用时的服务端行为（http 模式）
		transport    bool             // true=关闭服务端制造传输层故障
		seed         bool             // 先成功取一次，落快照
		mutate       string           // "" | "token" | "query" | "expired"
		wantDegraded bool
		wantErrCode  string // 非空则期望错误码
	}{
		{name: "服务端403不降级", handler: errHandler(403, "forbidden"), seed: true, wantErrCode: "forbidden"},
		{name: "服务端400不降级", handler: errHandler(400, "unsupported_filter"), seed: true, wantErrCode: "unsupported_filter"},
		{name: "服务端500不降级", handler: errHandler(500, "internal"), seed: true, wantErrCode: "internal"},
		{name: "传输故障有快照则降级", transport: true, seed: true, wantDegraded: true},
		{name: "传输故障无快照则报错", transport: true, wantErrCode: "transport"},
		{name: "传输故障他身份快照不降级", transport: true, seed: true, mutate: "token", wantErrCode: "transport"},
		{name: "传输故障他问题快照不降级", transport: true, seed: true, mutate: "query", wantErrCode: "transport"},
		{name: "传输故障过期快照不降级", transport: true, seed: true, mutate: "expired", wantErrCode: "transport"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// 预热用 200 行为，正式调用切到用例指定的行为
			current := http.Handler(okHandler())
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				current.ServeHTTP(w, r)
			}))
			defer srv.Close()
			dir := t.TempDir()
			tc := NewToolClient(srv.URL, "tok-alpha", dir)
			req := testReq()
			if c.seed {
				if _, err := tc.Retrieve(context.Background(), req); err != nil {
					t.Fatalf("预热快照失败: %v", err)
				}
			}
			if c.mutate != "" {
				mutateSnapshot(t, dir, tc, req, c.mutate)
			}
			if c.handler != nil {
				current = http.Handler(c.handler)
			}
			if c.transport {
				// 关闭服务端 → 传输层故障（连接被拒）
				srv.Close()
			}

			res, err := tc.Retrieve(context.Background(), req)
			if c.wantErrCode != "" {
				if err == nil {
					t.Fatalf("期望报错（%s），得成功结果 degraded=%v", c.wantErrCode, res.Degraded)
				}
				if res.Degraded {
					t.Fatalf("权限/参数类错误不得降级读快照")
				}
				if c.wantErrCode == "transport" {
					if !IsTransportError(err) {
						t.Fatalf("应是传输层错误，得 %v", err)
					}
				} else {
					var ae *APIError
					if !errors.As(err, &ae) {
						t.Fatalf("应是 APIError，得 %T %v", err, err)
					}
					if ae.Code != c.wantErrCode {
						t.Fatalf("错误码应 %s，得 %s", c.wantErrCode, ae.Code)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("期望成功（或降级），得 %v", err)
			}
			if res.Degraded != c.wantDegraded {
				t.Fatalf("degraded 应 %v，得 %v", c.wantDegraded, res.Degraded)
			}
			if c.wantDegraded {
				if len(res.Resp.Hits) == 0 {
					t.Fatal("降级结果应带快照证据")
				}
				if res.SnapshotTs == 0 {
					t.Fatal("降级结果应带快照时间戳")
				}
			}
		})
	}
}

// mutateSnapshot 篡改落盘快照：换身份 / 换问题 / 改时间（过期）。
func mutateSnapshot(t *testing.T, dir string, c *ToolClient, req model.RetrieveRequest, kind string) {
	t.Helper()
	path := c.snapshotPath(c.tokenHash(), c.queryHash(req))
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读快照失败: %v", err)
	}
	var snap snapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		t.Fatalf("解析快照失败: %v", err)
	}
	switch kind {
	case "token":
		snap.TokenHash = "deadbeefcafe"
	case "query":
		snap.QueryHash = "deadbeefcafe"
	case "expired":
		snap.Ts = time.Now().Add(-2 * DefaultSnapshotTTL).UnixMilli()
	}
	nb, _ := json.MarshalIndent(snap, "", "  ")
	if err := os.WriteFile(path, nb, 0o644); err != nil {
		t.Fatalf("写快照失败: %v", err)
	}
}

// TestSnapshotIsolation 快照文件按身份+问题分文件（不共用一个 project 文件）。
func TestSnapshotIsolation(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(okHandler())
	defer srv.Close()
	req := testReq()
	a := NewToolClient(srv.URL, "tok-alpha", dir)
	b := NewToolClient(srv.URL, "tok-beta", dir)
	if _, err := a.Retrieve(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Retrieve(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "snap_*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("两个身份应落两份快照，得 %d: %v", len(files), files)
	}
	// 不同问题的快照键也不同
	c := NewToolClient(srv.URL, "tok-alpha", dir)
	other := req
	other.Query = "另一个问题"
	if c.queryHash(req) == c.queryHash(other) {
		t.Fatal("不同问题应得到不同快照键")
	}
	if c.tokenHash() == b.tokenHash() {
		t.Fatal("不同身份应得到不同快照键")
	}
}
