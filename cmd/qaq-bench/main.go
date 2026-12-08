// Command qaq-bench 是 QAQ 评测 runner 的 CLI（BUILD-CONTRACT-BENCH）。
//
//	run             跑三层基线（bare-llm/naive-rag/enhanced），产逐题结果 JSONL
//	postprocess     读结果文件出后处理曲线数据（bands/敏感性/消融/校准，零 LLM）
//	evidence-export 从结果 evidence_refs + SQLite 导出 judge-v3 证据 sidecar
//
// 每个命令输出一行 JSON 到 stdout；错误输出 {"error":{...}} 到 stderr 并非零退出。
package main

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/client"
	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/credit"
	"github.com/Yorha9e/qaq-agent/internal/gov"
	"github.com/Yorha9e/qaq-agent/internal/signals"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "用法: qaq-bench <run|postprocess|rescore|gov-metrics|evidence-replay|export-gate-metrics|evidence-export> [flags]")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = cmdRun(os.Args[2:])
	case "postprocess":
		err = cmdPostprocess(os.Args[2:])
	case "rescore":
		err = cmdRescore(os.Args[2:])
	case "gov-metrics":
		err = cmdGovMetrics(os.Args[2:])
	case "evidence-replay":
		err = cmdEvidenceReplay(os.Args[2:])
	case "export-gate-metrics":
		err = cmdExportGateMetrics(os.Args[2:])
	case "evidence-export":
		err = cmdEvidenceExport(os.Args[2:])
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n", os.Args[1])
		os.Exit(2)
	}
	if err != nil {
		emitErr(err)
		os.Exit(1)
	}
}

// ---- run ----

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var (
		configPath  = fs.String("config", "config-bench.toml", "配置文件")
		server      = fs.String("server", "http://127.0.0.1:8096", "服务端 base URL")
		token       = fs.String("token", "bench-token", "Bearer token")
		baseline    = fs.String("baseline", "enhanced", "bare-llm|naive-rag|enhanced")
		mode        = fs.String("mode", "regress", "full|regress")
		order       = fs.String("order", "grouped", "grouped|interleaved")
		claims      = fs.String("claims", "modeA", "modeA|modeB")
		set         = fs.String("set", "bench-questions/bench-questions-v0.jsonl", "题集 JSONL")
		out         = fs.String("out", "bench-results/results.jsonl", "结果 JSONL 输出")
		traceDir    = fs.String("trace-dir", "bench-results/traces", "trace 根目录（每次运行写 trace-dir/<run-id>/）")
		runID       = fs.String("run-id", "", "本次运行标识（trace 子目录名；空=自动生成）")
		concurrency = fs.Int("concurrency", 4, "并发度")
		sample      = fs.Int("sample", 0, "分层抽样 N 题（0=全取）")
		split       = fs.String("split", "", "按 split 过滤 tune|valid（空=全取）")
		origin      = fs.String("origin", "", "按 origin 过滤 erb|supplement（空=全取）")
		expect      = fs.String("expect", "", "按 expect_action 过滤 A0|A1|A2|A3|A4（空=全取）")
		seed        = fs.Int64("seed", 42, "抽样/打散 seed")
		temperature = fs.Float64("temperature", -1, "被测模型温度（<0=取 config）")
		db          = fs.String("db", "bench.db", "家族映射来源 SQLite（bench.db）；空=关闭家族口径（严格 path 匹配）")
		govManifest = fs.String("gov-manifest", "", "可选 beta gov manifest JSONL；只增加结果 gov 扩展块")
		govLambda   = fs.Float64("gov-lambda", 0, "[beta] fuse_v0 时的 λ（本 run 路径不支持 fuse_v0，该参数无效）")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	// F7：被测温度可由 CLI 覆盖 config（顺序轴对照跑用 temperature=0 消除采样噪声）。
	if *temperature >= 0 {
		cfg.LLM.Temperature = *temperature
	}
	// 前置校验：非法枚举值直接报错（不跑一遍才在逐题 error 里暴露）
	switch *baseline {
	case bench.BaselineBare, bench.BaselineNaive, bench.BaselineEnhanced:
	default:
		return fmt.Errorf("run: -baseline 须为 bare-llm|naive-rag|enhanced，收到 %q", *baseline)
	}
	switch *claims {
	case bench.ClaimsModeA, bench.ClaimsModeB:
	default:
		return fmt.Errorf("run: -claims 须为 modeA|modeB，收到 %q", *claims)
	}
	switch *order {
	case "grouped", "interleaved":
	default:
		return fmt.Errorf("run: -order 须为 grouped|interleaved，收到 %q", *order)
	}
	switch *mode {
	case "full", "regress":
	default:
		return fmt.Errorf("run: -mode 须为 full|regress，收到 %q", *mode)
	}
	questions, err := bench.LoadQuestions(*set)
	if err != nil {
		return err
	}
	// mode=regress → valid 子集快速回归；full → 全部
	if *mode == "regress" && *split == "" {
		questions = bench.FilterSplit(questions, "valid")
	}
	questions = bench.FilterSplit(questions, *split)
	questions = bench.FilterOrigins(questions, *origin)
	if *expect != "" {
		questions = bench.FilterExpectAction(questions, *expect)
		if len(questions) == 0 {
			return fmt.Errorf("run: -expect %q 下没有题目", *expect)
		}
	}
	// 分层抽样（smoke）
	if *sample > 0 {
		questions = bench.StratifiedSample(questions, *sample, func(q bench.Question) string { return q.ExpectAction }, *seed)
	}
	// 执行顺序轴
	switch *order {
	case "interleaved":
		questions = bench.OrderInterleaved(questions, *seed)
	case "grouped":
		questions = bench.OrderGrouped(questions)
	}

	if *runID == "" {
		// F17：每次运行用独立 trace 子目录，避免多批 trace 混在一起产生孤儿。
		*runID = fmt.Sprintf("%s-%s-%s-%s", *baseline, *claims, *order, time.Now().Format("20060102-150405"))
	}
	runner, err := bench.NewRunnerWithRun(cfg, *server, *token, *traceDir, *runID)
	if err != nil {
		return err
	}
	// 家族级引用命中判定：启动时从 bench.db 加载家族映射（alias/duplicate 连通分量）。
	// -db 为空 → 不加载，走严格 path 口径（向后兼容）；加载失败 → fail-closed（宁可报错，
	// 不用缺失/错误的家族映射静默改判）。
	if *db != "" {
		fam, ferr := bench.LoadFamily(*db)
		if ferr != nil {
			return ferr
		}
		runner.SetFamily(fam)
	}
	if *govManifest != "" {
		manifests, err := gov.LoadManifestJSONL(*govManifest)
		if err != nil {
			return err
		}
		runner.SetGovManifests(manifests)
	}
	if cfg.Beta.FuseV0 {
		// §P2-1：`qaq-bench run` 路径不支持 gov fuse（Mode A/多域走 runner=credit fuse，
		// Mode B 单域走 pipeline=可能 gov fuse → 混合口径且结果无标记）→ 显式拒绝。
		return fmt.Errorf("%w（-gov-lambda=%v 在本路径无效；λ 扫描请用 `qaq-bench gov-metrics`）",
			bench.GovFuseUnsupportedErr, *govLambda)
	}
	startedAt := time.Now().Format(time.RFC3339)
	results := runner.Run(context.Background(), questions, bench.RunConfig{
		Baseline: *baseline, ClaimsMode: *claims, Order: *order, Concurrency: *concurrency,
	})
	finishedAt := time.Now().Format(time.RFC3339)

	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	// 行级溯源戳：每行标 run_id + run_at（取运行起始时刻；精确区间见旁档）。
	for i := range results {
		results[i].RunID = *runID
		results[i].RunAt = startedAt
	}
	if err := writeResults(*out, results); err != nil {
		return err
	}
	// 运行元数据旁档 <out>.meta.json：时间戳 + mode + 全参数（复盘溯源；
	// 与行内 run_id/run_at 互补——旁档管"这次运行"，行字段管"这行属于哪次运行"）。
	meta := map[string]any{
		"run_id": *runID, "started_at": startedAt, "finished_at": finishedAt,
		"baseline": *baseline, "claims_mode": *claims, "mode": *mode, "order": *order,
		"split": *split, "expect": *expect, "origin": *origin,
		"sample": *sample, "concurrency": *concurrency, "seed": *seed,
		"temperature": cfg.LLM.Temperature, "set": *set, "out": *out,
		"server": *server, "config": *configPath, "n": len(results),
	}
	if mb, err := json.MarshalIndent(meta, "", "  "); err == nil {
		_ = os.WriteFile(*out+".meta.json", mb, 0o644)
	}
	sum := bench.Summarize(results)
	emit(map[string]any{
		"cmd": "run", "baseline": *baseline, "mode": *mode, "order": *order,
		"claims_mode": *claims, "n": len(results), "out": *out,
		"temperature": cfg.LLM.Temperature, "summary": sum,
	})
	return nil
}

func writeResults(path string, results []bench.Result) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	w := bufio.NewWriter(f)
	defer func() { _ = w.Flush() }()
	for i := range results {
		b, err := json.Marshal(&results[i])
		if err != nil {
			return err
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
		_ = w.WriteByte('\n')
	}
	return nil
}

// ---- rescore ----

// cmdRescore 用当前判定口径重算归档结果的机判字段（零 LLM 成本、纯函数）。
// 用途：判定口径变更（如 R2 机判双面确认、家族级引用命中）后，让 bench-results/ 的归档数据
// 与当前代码一致，无需重跑模型。-out 为空时原地重写。
//
// -db 加载家族映射（alias/duplicate 连通分量）启用家族级引用命中判定；
// -db 为空 → 严格 path 口径（向后兼容）。diff 只落在 ref_hit/ref_subset/ref_strict/
// machine_ok/double_sided 既有重算字段上。
//
// **口径声明（§F1）**：rescore 只重算**机判 metrics**。归档行不含检索命中
// （没有 hits/sim/matched_by），因此 rescore 的 diff=0 **不能**证明证据集、
// answer_credit、citations 或硬护栏输入未变。证据集层面的对照见
// `qaq-bench gov-metrics` 产出的 qual_gate_comparison（旧门/新门候选池对照）。
func cmdRescore(args []string) error {
	fs := flag.NewFlagSet("rescore", flag.ContinueOnError)
	var (
		setPath = fs.String("set", "bench-questions/bench-questions-v0.jsonl", "题集 JSONL")
		results = fs.String("results", "bench-results/results.jsonl", "结果 JSONL（可逗号分隔多文件）")
		outPath = fs.String("out", "", "输出 JSONL（空=原地重写）")
		db      = fs.String("db", "bench.db", "家族映射来源 SQLite（bench.db）；空=关闭家族口径（严格 path 匹配）")
		diffOut = fs.String("diff-out", "", "可选：把本次 rescore 的 diff 写成 JSON（含口径声明）")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	qs, err := bench.LoadQuestions(*setPath)
	if err != nil {
		return err
	}
	// 家族映射（-db 为空 → nil，严格口径；加载失败 → fail-closed）
	var fam bench.Family
	if *db != "" {
		fam, err = bench.LoadFamily(*db)
		if err != nil {
			return err
		}
	}
	files := []string{}
	for _, p := range strings.Split(*results, ",") {
		if p = strings.TrimSpace(p); p != "" {
			files = append(files, p)
		}
	}
	changedDS := 0     // double_sided 变化行数
	changedMetric := 0 // ref_hit/ref_subset/ref_strict/machine_ok 任一变化行数
	totalRows := 0
	for _, f := range files {
		rs, err := loadResults(f)
		if err != nil {
			return err
		}
		out := bench.RescoreWithFamily(rs, qs, fam)
		target := *outPath
		if target == "" {
			target = f
		}
		if err := writeResults(target, out); err != nil {
			return err
		}
		totalRows += len(rs)
		for i := range rs {
			if rs[i].DoubleSided != out[i].DoubleSided {
				changedDS++
			}
			if metricsRefChanged(rs[i].Metrics, out[i].Metrics) {
				changedMetric++
			}
		}
	}
	if *diffOut != "" {
		diff := map[string]any{
			"schema_version":     "qaq-rescore-diff-v1",
			"scope":              "metrics_only",
			"files":              files,
			"rows":               totalRows,
			"changed_rows":       changedMetric,
			"changes":            []any{},
			"hard_guard_changes": []any{},
			"note": "rescore 只重算机判 metrics（ref_hit/ref_subset/ref_strict/machine_ok/double_sided）。" +
				"归档行不含检索命中（hits/sim/matched_by），因此 diff=0 **不能**证明证据集、answer_credit、" +
				"citations 或硬护栏输入未变；证据集层面的对照见 gov-metrics 的 qual_gate_comparison。",
		}
		if err := writeGovJSONAtomic(*diffOut, diff); err != nil {
			return err
		}
	}
	emit(map[string]any{
		"cmd": "rescore", "files": len(files),
		"family_paths":              len(fam),
		"rows":                      totalRows,
		"rows_double_sided_changed": changedDS,
		"rows_ref_metrics_changed":  changedMetric,
		"scope":                     "metrics_only",
		"note":                      "只重算机判 metrics；不能据此证明证据集/answer_credit/citations 未变（归档行无 hits）。",
		"diff_out":                  *diffOut,
		"out":                       *outPath,
	})
	return nil
}

// metricsRefChanged 判断引用命中相关机判字段是否变化（ref_hit/ref_subset/ref_strict/machine_ok）。
func metricsRefChanged(a, b *bench.MetricJudge) bool {
	if a == nil || b == nil {
		return a != b
	}
	return a.RefHit != b.RefHit ||
		a.RefSubset != b.RefSubset ||
		a.RefStrict != b.RefStrict ||
		a.MachineOK != b.MachineOK
}

// ---- postprocess ----

func cmdPostprocess(args []string) error {
	fs := flag.NewFlagSet("postprocess", flag.ContinueOnError)
	var (
		configPath  = fs.String("config", "config-bench.toml", "配置文件（读 [risk.costs]）")
		results     = fs.String("results", "bench-results/results.jsonl", "结果 JSONL（可逗号分隔多文件）")
		outDir      = fs.String("out", "bench-results", "输出目录")
		baseWeights = fs.String("weights", "", "基准权重 fresh,auth,scope,anchor（空=取 config）")
		calibSplit  = fs.String("calib-split", "tune", "权重校准输入分集（tune|valid；空=全部）")
		calibRes    = fs.String("calib-results", "", "权重校准用的结果 JSONL（默认取 -results 里 split 匹配的行）")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	costs := loadRiskCosts(*configPath)
	rs, err := loadResults(*results)
	if err != nil {
		return err
	}
	allRows := bench.BuildPostRows(rs)
	// 后处理只吃 **enhanced 行**（有五信号分解与 answer_credit）；bare/naive 无 credit，
	// 参与 bands 扫描会把路由全压到 A4（污染曲线）。
	rows := make([]bench.PostRow, 0, len(allRows))
	skipped := 0
	for _, row := range allRows {
		if row.Signals == nil {
			skipped++
			continue
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return fmt.Errorf("postprocess: 没有带五信号分解的行（只支持 enhanced 结果）")
	}
	// F18：权重校准只用 tune 集（不得用 valid 集调参——否则评估集被污染）。
	// 校准输入可来自独立的结果文件（-calib-results，如 tune 分片的运行）。
	calibSrc := rows
	if *calibRes != "" {
		crs, err := loadResults(*calibRes)
		if err != nil {
			return err
		}
		calibSrc = nil
		for _, row := range bench.BuildPostRows(crs) {
			if row.Signals == nil {
				continue
			}
			calibSrc = append(calibSrc, row)
		}
		if len(calibSrc) == 0 {
			return fmt.Errorf("postprocess: -calib-results 里没有带五信号分解的行")
		}
	}
	calibRows := calibSrc
	if *calibSplit != "" {
		calibRows = nil
		for _, row := range calibSrc {
			if row.Split == *calibSplit {
				calibRows = append(calibRows, row)
			}
		}
		if len(calibRows) == 0 {
			return fmt.Errorf("postprocess: split=%q 下没有可校准的行（校准集须与评估集分离）", *calibSplit)
		}
	}
	calc := credit.NewCalculator(cfg)
	base := []float64{cfg.Credit.Weights.Fresh, cfg.Credit.Weights.Auth, cfg.Credit.Weights.Scope, cfg.Credit.Weights.Anchor}
	if *baseWeights != "" {
		if w, err := parseWeights(*baseWeights); err == nil {
			base = w
		}
	}

	// 1. bands 扫描（两曲线数据 + 分歧点）
	bandScan := bench.ScanBands(rows, costs)
	// 2. 成本比敏感性
	sens := bench.ScanSensitivity(rows, costs, []float64{0.5, 1.0, 1.5, 2.0})
	// 3. 信号消融
	ablation := bench.ScanAblation(rows, calc, costs)
	// 4. 权重校准（tune 集；目标口径见 CalibResult.ObjectiveNote）
	calib := bench.Calibrate(calibRows, calc, base, costs)
	calib.Split = *calibSplit

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	// 落盘：bands JSON + CSV、敏感性、消融、校准
	writeJSONFile(filepath.Join(*outDir, "bands.json"), bandScan)
	writeBandsCSV(filepath.Join(*outDir, "bands.csv"), bandScan)
	writeJSONFile(filepath.Join(*outDir, "sensitivity.json"), sens)
	writeJSONFile(filepath.Join(*outDir, "ablation.json"), ablation)
	writeJSONFile(filepath.Join(*outDir, "calibration.json"), calib)

	emit(map[string]any{
		"cmd": "postprocess", "rows": len(rows), "rows_skipped_no_signals": skipped,
		"calibration_rows": len(calibRows), "calibration_split": *calibSplit,
		"calibration_results": *calibRes,
		"costs":               costs, "out": *outDir,
		"bands_accuracy_optimal":   bandScan.AccuracyOpt,
		"bands_cost_optimal":       bandScan.CostOpt,
		"bands_divergence":         bandScan.Divergence,
		"bands_note":               bandScan.Note,
		"calibration_best_weights": calib.BestWeights,
		"calibration_gain":         calib.BestObjective - calib.BaseObjective,
	})
	return nil
}

// ---- gov-metrics ----

func cmdGovMetrics(args []string) error {
	fs := flag.NewFlagSet("gov-metrics", flag.ContinueOnError)
	var (
		configPath    = fs.String("config", "config-bench.toml", "配置文件（credit/min_sim）")
		manifest      = fs.String("manifest", "", "gov manifest JSONL")
		scope         = fs.String("scope", "", "实验 scope；空=从 manifest.source_system 推断，多来源为 mixed")
		labels        = fs.String("labels", "bench-corpus/beta/gov-labels.jsonl", "人工标签 JSONL（空=跳过）")
		results       = fs.String("results", "", "可选结果 JSONL（逗号分隔）；统计逐题 gov 块覆盖")
		out           = fs.String("out", "bench-results/beta/gov-bench-metrics.json", "指标 JSON 输出")
		server        = fs.String("server", "", "可选 qaqd URL；非空则执行零 LLM λ 探针")
		token         = fs.String("token", "bench-token", "Bearer token")
		set           = fs.String("set", "bench-questions/bench-questions-v0.jsonl", "探针题集")
		db            = fs.String("db", "bench.db", "家族映射 SQLite（空=严格 path）")
		claims        = fs.String("claims", "modeB", "modeA|modeB")
		concurrency   = fs.Int("concurrency", 3, "探针并发（1..3）")
		k             = fs.Int("k", bench.DefaultGovProbeK, "探针检索深度（默认与生产 top_k=20 一致；服务端 pool_cap 仍冻结）")
		qualMode      = fs.String("qualification-mode", "", "探针候选池资格门口径：legacy|beta（空=沿用配置 [bench].gov_probe_qualification_mode，缺省 beta）")
		conflictScope = fs.String("conflict-scope", "", "conflict 语义：preserve|entry|doc（空=entry，条目级硬删对照臂；**与生产管道对齐请显式传 preserve**：冲突保留→A3；doc=文档级硬删对照臂）")
		lambdas       = fs.String("lambdas", "0.1,0.2,0.4,0.8", "λ 扫描集合（λ=0 同族对照点自动加入）")
		fuseOut       = fs.String("fuse-out", "", "可选：把 λ 扫描单独写成 <base>.json / <base>.md")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *manifest == "" {
		return fmt.Errorf("gov-metrics: -manifest required")
	}
	if *concurrency < 1 || *concurrency > 3 {
		return fmt.Errorf("gov-metrics: -concurrency must be 1..3")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	manifests, err := gov.LoadManifestJSONL(*manifest)
	if err != nil {
		return err
	}
	actualScope := strings.TrimSpace(*scope)
	if actualScope == "" {
		actualScope = gov.InferManifestScope(manifests)
	}
	var humanLabels []gov.HumanLabel
	if *labels != "" {
		humanLabels, err = gov.LoadLabelsJSONL(*labels)
		if err != nil {
			return err
		}
	}
	payload := bench.GovBenchMetrics{
		SchemaVersion: gov.SchemaVersion, Scope: actualScope,
		Summary: gov.SummarizeManifests(manifests, humanLabels),
	}
	// 旧 schema / 缺 registration 的 manifest 会带显式提示——不静默（§R4）。
	if notices := gov.ManifestNotices(manifests); len(notices) > 0 {
		payload.ManifestNotices = notices
	}
	if *results != "" {
		rs, err := loadResults(*results)
		if err != nil {
			return err
		}
		payload.ResultCoverage = bench.SummarizeGovResults(rs)
	}
	if *server != "" {
		questions, err := bench.LoadQuestions(*set)
		if err != nil {
			return err
		}
		var family bench.Family
		if *db != "" {
			family, err = bench.LoadFamily(*db)
			if err != nil {
				return err
			}
		}
		// 探针候选池的资格门口径：flag 默认空 → 沿用配置 [bench].gov_probe_qualification_mode
		//（缺省 beta = 与生产管道同口径）。flag 显式给出时才覆盖。
		if strings.TrimSpace(*qualMode) != "" {
			mode, err := signals.ParseQualMode(*qualMode)
			if err != nil {
				return err
			}
			cfg.Bench.GovProbeQualificationMode = string(mode)
		}
		tools := client.NewToolClient(*server, *token, "")
		pools, err := bench.RetrieveGovProbePools(context.Background(), tools, questions, *claims, *k, *concurrency)
		if err != nil {
			return err
		}
		lambdas, err := parseLambdas(*lambdas)
		if err != nil {
			return err
		}
		// conflict 语义：entry（默认，条目级硬删对照）/ preserve（目标生产语义：冲突保留→A3）/ doc（文档级硬删对照）。
		scope, err := bench.ParseConflictScope(*conflictScope)
		if err != nil {
			return err
		}
		scan, err := bench.ScanGovFuseWithOptions(cfg, pools, manifests, family, *claims, lambdas,
			bench.GovProbeOptions{ConflictScope: scope})
		if err != nil {
			return err
		}
		scan.Scope = actualScope
		scan.K, scan.Concurrency = *k, *concurrency
		payload.FuseScan = &scan
		// §8 验收自证：同一候选池上对照 legacy / beta 两种资格门（真实检索数据，非合成）。
		gate := bench.CompareQualGatesOnPools(cfg, pools)
		payload.QualGate = &gate
		if *fuseOut != "" {
			base := strings.TrimSuffix(*fuseOut, ".json")
			if err := writeGovJSONAtomic(base+".json", scan); err != nil {
				return err
			}
			if err := writeGovTextAtomic(base+".md", bench.RenderGovFuseReport(scan)); err != nil {
				return err
			}
		}
	}
	if err := writeGovJSONAtomic(*out, payload); err != nil {
		return err
	}
	reportPath := strings.TrimSuffix(*out, ".json") + ".md"
	if err := writeGovTextAtomic(reportPath, bench.RenderGovBenchReport(payload)); err != nil {
		return err
	}
	emit(map[string]any{
		"cmd": "gov-metrics", "scope": actualScope, "documents": payload.Summary.TotalDocuments,
		"labels": payload.Summary.Labels.Matched, "out": *out, "report": reportPath,
		"fuse_scan": payload.FuseScan != nil,
	})
	return nil
}

func parseLambdas(s string) ([]float64, error) {
	parts := strings.Split(s, ",")
	out := make([]float64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return nil, fmt.Errorf("gov-metrics: invalid lambda %q", p)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("gov-metrics: at least one lambda required")
	}
	return out, nil
}

// ---- evidence-replay ----

// cmdEvidenceReplay 用当前检索 + 指定资格门重放归档结果的**证据集**（零 LLM）。
//
// 这是 §8 的证据集级自证：普通 rescore 只重算机判 metrics（归档行没有 hits），
// 无法证明证据集未变；本命令用同一套评估代码重放检索并逐题比对证据集。
func cmdEvidenceReplay(args []string) error {
	fs := flag.NewFlagSet("evidence-replay", flag.ContinueOnError)
	var (
		configPath = fs.String("config", "config-bench.toml", "配置文件（min_sim/top_k）")
		results    = fs.String("results", "bench-results/full-enhanced-modeA.jsonl", "归档结果 JSONL（可逗号分隔多文件）")
		set        = fs.String("set", "bench-questions/bench-questions-v0.jsonl", "题集 JSONL")
		server     = fs.String("server", "http://127.0.0.1:8096", "服务端 base URL")
		token      = fs.String("token", "bench-token", "Bearer token")
		gates      = fs.String("gates", "legacy,beta", "要对照的资格门（逗号分隔）")
		out        = fs.String("out", "bench-results/beta/evidence-replay.json", "输出 JSON（同名 .md 出报告）")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	questions, err := bench.LoadQuestions(*set)
	if err != nil {
		return err
	}
	tools := client.NewToolClient(*server, *token, "")
	var modes []signals.QualMode
	for _, raw := range strings.Split(*gates, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		mode, err := signals.ParseQualMode(raw)
		if err != nil {
			return err
		}
		modes = append(modes, mode)
	}
	byFile := map[string]map[string]bench.EvidenceReplayReport{}
	summary := map[string]any{}
	for _, path := range strings.Split(*results, ",") {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		rs, err := loadResults(path)
		if err != nil {
			return err
		}
		gatesOut := map[string]bench.EvidenceReplayReport{}
		for _, mode := range modes {
			report, err := bench.ReplayEvidenceSets(context.Background(), cfg, rs, questions, tools, mode)
			if err != nil {
				return err
			}
			report.ResultsFile = path
			gatesOut[string(mode)] = report
			summary[path+"/"+string(mode)] = map[string]any{
				"rows": report.Rows, "matched": report.Matched, "mismatched": report.Mismatched,
				"skipped": report.Skipped, "diff_kinds": report.DiffKinds,
				"missing_refs": report.MissingRefs, "missing_refs_still_in_corpus": report.MissingInDB,
				"missing_refs_not_in_corpus": report.MissingGone,
				"by_domain_count":            report.ByDomainCount,
			}
		}
		byFile[path] = gatesOut
	}
	payload := map[string]any{
		"schema_version": "gov-evidence-replay-v3",
		"files":          byFile,
	}
	if err := writeGovJSONAtomic(*out, payload); err != nil {
		return err
	}
	reportPath := strings.TrimSuffix(*out, ".json") + ".md"
	if err := writeGovTextAtomic(reportPath, bench.RenderEvidenceReplayReport(byFile)); err != nil {
		return err
	}
	emit(map[string]any{
		"cmd": "evidence-replay", "results": *results, "out": *out, "report": reportPath, "summary": summary,
	})
	return nil
}

// ---- IO 辅助 ----

func loadResults(spec string) ([]bench.Result, error) {
	var out []bench.Result
	for _, p := range strings.Split(spec, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var r bench.Result
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("解析结果行失败: %w", err)
			}
			out = append(out, r)
		}
		_ = f.Close()
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// riskCostsTOML 用于从 config 读 [risk.costs]（config.Config 未含该段，单独解码）。
type riskCostsTOML struct {
	Risk struct {
		Costs struct {
			WrongProject   float64 `toml:"wrong_project"`
			Fabricated     float64 `toml:"fabricated"`
			CorrectAbstain float64 `toml:"correct_abstain"`
			AskExtra       float64 `toml:"ask_extra"`
		} `toml:"costs"`
	} `toml:"risk"`
}

func loadRiskCosts(configPath string) bench.CostTable {
	def := bench.DefaultCosts()
	var rc riskCostsTOML
	if _, err := toml.DecodeFile(configPath, &rc); err != nil {
		return def
	}
	c := bench.CostTable{
		WrongProject:   rc.Risk.Costs.WrongProject,
		Fabricated:     rc.Risk.Costs.Fabricated,
		CorrectAbstain: rc.Risk.Costs.CorrectAbstain,
		AskExtra:       rc.Risk.Costs.AskExtra,
	}
	// 零值兜底（未配置则用默认）
	if c.WrongProject == 0 {
		c.WrongProject = def.WrongProject
	}
	if c.Fabricated == 0 {
		c.Fabricated = def.Fabricated
	}
	if c.CorrectAbstain == 0 {
		c.CorrectAbstain = def.CorrectAbstain
	}
	if c.AskExtra == 0 {
		c.AskExtra = def.AskExtra
	}
	return c
}

func parseWeights(s string) ([]float64, error) {
	parts := strings.Split(s, ",")
	if len(parts) != 4 {
		return nil, fmt.Errorf("weights 需 4 个逗号分隔值")
	}
	w := make([]float64, 4)
	for i, p := range parts {
		var f float64
		if _, err := fmt.Sscanf(strings.TrimSpace(p), "%g", &f); err != nil {
			return nil, err
		}
		w[i] = f
	}
	return w, nil
}

func writeJSONFile(path string, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(path, b, 0o644)
}

func writeGovJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeGovTextAtomic(path, string(b)+"\n")
}

func writeGovTextAtomic(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gov-metrics-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = tmp.Close(); _ = os.Remove(tmpPath) }()
	if _, err := tmp.WriteString(text); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func writeBandsCSV(path string, scan bench.BandScan) {
	f, err := os.Create(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	w := csv.NewWriter(f)
	defer func() { w.Flush() }()
	_ = w.Write([]string{"answer_band", "caveat_band", "clarify_band", "accuracy", "cost_mean", "cost_sum",
		"answered", "abstained", "cost_wrong_project", "cost_fabricated", "cost_ask_extra",
		"cost_correct_abstain", "degenerate_all_abstain"})
	for _, p := range scan.Points {
		_ = w.Write([]string{
			fmt.Sprintf("%.2f", p.Answer), fmt.Sprintf("%.2f", p.Caveat), fmt.Sprintf("%.2f", p.Clarify),
			fmt.Sprintf("%.4f", p.Accuracy), fmt.Sprintf("%.4f", p.CostMean), fmt.Sprintf("%.2f", p.CostSum),
			fmt.Sprintf("%d", p.Answered), fmt.Sprintf("%d", p.Abstained),
			fmt.Sprintf("%d", p.CostWrongProject), fmt.Sprintf("%d", p.CostFabricated),
			fmt.Sprintf("%d", p.CostAskExtra), fmt.Sprintf("%d", p.CostCorrectAbstain),
			fmt.Sprintf("%t", p.DegenerateAllAbstain),
		})
	}
}

func emit(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		emitErr(err)
		os.Exit(1)
	}
	fmt.Println(string(b))
}

func emitErr(err error) {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"code": "error", "message": err.Error()}})
	fmt.Fprintf(os.Stderr, "%s\n", string(b))
}
