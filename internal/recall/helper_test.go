package recall

import "github.com/Yorha9e/qaq-agent/internal/model"

// allVisible 测试用全可见隔离谓词（仍按 vector.Filter 语义硬过滤已失效）。
func allVisible() Visibility {
	return Visibility{
		CanSee: func(scope, project string) bool { return true },
		Match:  func(project, scope, status string) bool { return status != model.StatusDeprecated },
	}
}

// scopedVisible 测试用隔离谓词：只可见指定 scope 集合（隔离回归用）。
func scopedVisible(see func(scope, project string) bool) Visibility {
	return Visibility{
		CanSee: see,
		Match:  func(project, scope, status string) bool { return status != model.StatusDeprecated },
	}
}
