package main

import "testing"

// TestSubcommandFlagsNoConflict 各子命令的 flag 注册不得重名。
// 全局 flag（-threads/-trace-dir/-snapshots…）与子命令自有 flag（feedback 的 -trace）并存，
// 重名会在 Parse 时 panic（flag redefined）——此处逐个子命令注册一遍以兜底。
func TestSubcommandFlagsNoConflict(t *testing.T) {
	cases := map[string]func([]string) error{
		"ask":             cmdAsk,
		"ingest":          cmdIngest,
		"feedback":        cmdFeedback,
		"regress":         cmdRegress,
		"export-snapshot": cmdExport,
		"import-snapshot": cmdImport,
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("flag 注册冲突（panic）: %v", r)
				}
			}()
			// -h 只触发 flag 注册与帮助输出，不执行业务动作
			_ = fn([]string{"-h"})
		})
	}
}
