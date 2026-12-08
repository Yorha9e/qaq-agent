package recall

import (
	"math"
	"reflect"
	"testing"
)

func TestFuseMultiChannelAccumulates(t *testing.T) {
	channels := [][]string{
		{"a", "b"}, // a 排名1、b 排名2
		{"a", "c"}, // a 排名1、c 排名2
	}
	scores := Fuse(channels, 60)
	// a 在两路均排名1：1/61 + 1/61 = 2/61。
	wantA := 2.0 / 61.0
	if math.Abs(scores["a"]-wantA) > 1e-12 {
		t.Fatalf("a 的 rrf=%.6f，期望 %.6f", scores["a"], wantA)
	}
	// b、c 各在一路排名2：1/62。
	if math.Abs(scores["b"]-1.0/62.0) > 1e-12 || math.Abs(scores["c"]-1.0/62.0) > 1e-12 {
		t.Fatalf("b/c 的 rrf 应=1/62：b=%.6f c=%.6f", scores["b"], scores["c"])
	}
}

func TestFuseSingleChannelDegenerate(t *testing.T) {
	scores := Fuse([][]string{{"x", "y", "z"}}, 60)
	if math.Abs(scores["x"]-1.0/61.0) > 1e-12 {
		t.Fatalf("单路 rank1 应=1/61，得 %.6f", scores["x"])
	}
	if math.Abs(scores["y"]-1.0/62.0) > 1e-12 || math.Abs(scores["z"]-1.0/63.0) > 1e-12 {
		t.Fatalf("单路递减错：y=%.6f z=%.6f", scores["y"], scores["z"])
	}
}

func TestTopKTieBreakByChunkID(t *testing.T) {
	scores := map[string]float64{"c_zzz": 0.5, "c_aaa": 0.5, "c_mmm": 0.9}
	got := TopK(scores, 40)
	want := []string{"c_mmm", "c_aaa", "c_zzz"} // 0.9 最高；0.5 并列按 chunk_id
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("TopK=%v，期望 %v", got, want)
	}
}

func TestTopKPoolCap(t *testing.T) {
	scores := map[string]float64{"a": 0.9, "b": 0.8, "c": 0.7, "d": 0.6}
	got := TopK(scores, 2)
	if !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("pool_cap=2 应取前 2：%v", got)
	}
}

// TestRRFUnionAnyChannel 任一路认可即入候选（禁 AND）：仅出现在单路的 chunk 也在并集里。
func TestRRFUnionAnyChannel(t *testing.T) {
	channels := [][]string{
		{"a"}, // 仅 dense
		{"b"}, // 仅 bm25
	}
	scores := Fuse(channels, 60)
	if _, ok := scores["a"]; !ok {
		t.Fatal("a 应在并集")
	}
	if _, ok := scores["b"]; !ok {
		t.Fatal("b 应在并集（任一路认可即入）")
	}
}
