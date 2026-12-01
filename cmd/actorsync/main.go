package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/icezxf/actor-em/internal/actorsync"
)

func main() {
	cfg := LoadConfig()

	var (
		refresh     string
		refreshAll  bool
		fillMissing bool
		fillFields  string
		fillOrder   string
		fillMinAge  int
		noXlsx      bool
		backfill    bool
		stashList     string
		refreshStored bool
		applyChoices  bool
		fixAliases    bool
		only          string
	)

	flag.IntVar(&cfg.Limit, "limit", cfg.Limit, "本轮最多处理多少个演员（0 = 不限）")
	flag.BoolVar(&cfg.DryRun, "dry-run", cfg.DryRun, "只打印结果，不写本地文件")
	flag.BoolVar(&cfg.Verbose, "verbose", cfg.Verbose, "打印每个数据源的命中情况")
	flag.BoolVar(&refreshAll, "refresh-all", false, "重抓库里所有演员（耗时最长；配合 --limit 0 才是全量）")
	flag.StringVar(&refresh, "refresh", "", "重抓指定演员，逗号分隔；名字不在字典里也行（会当新人抓），例如 --refresh 小凑四叶,三上悠亚")
	flag.BoolVar(&fillMissing, "fill-missing", false, "只重抓有缺字段的已有演员，只填空位不覆盖已有值")
	flag.StringVar(&fillFields, "fill-fields", "", "配合 --fill-missing：要补的字段，逗号分隔；留空=全部可补字段")
	flag.StringVar(&fillOrder, "fill-order", "complete", "配合 --fill-missing 的挑人顺序：complete=最完整优先（产出最高）/ missing=缺得最多优先 / name=按名字")
	flag.IntVar(&fillMinAge, "fill-min-age", 0, "配合 --fill-missing：抓过的记退避 N 天，N 天内不再重抓，避免每轮都是同一批人（0=不跳过）")
	flag.StringVar(&cfg.DataFile, "data", cfg.DataFile, "数据文件路径，默认 actors.jsonl")
	flag.StringVar(&cfg.ManifestFile, "manifest", cfg.ManifestFile, "manifest 路径")
	flag.StringVar(&cfg.NamesFile, "names", cfg.NamesFile, "演员清单 txt 路径，一行一个名字")
	flag.StringVar(&cfg.XlsxFile, "xlsx", cfg.XlsxFile, "导出的 Excel 路径")
	flag.BoolVar(&noXlsx, "no-xlsx", false, "不导出 Excel")
	flag.BoolVar(&backfill, "backfill", false, "只用 MDCx 离线档案补空字段（生日/三围/标签/身高/罩杯/出道年），不联网、不需要 API Key")
	// 老名字保留，脚本里还在用
	flag.BoolVar(&backfill, "backfill-birthday", false, "同 --backfill（旧名）")
	flag.StringVar(&stashList, "stash-list", "", "StashDB 欧美模式：UUID 清单文件（一行一个 UUID）；只用这份清单，不掺日系字典。配合 --data 写独立库")
	flag.StringVar(&only, "only", "", "只处理这些演员（逗号分隔，忽略字典全量清单）；用于单独新增/刷新指定的人")
	flag.BoolVar(&fixAliases, "fix-aliases", false, "用 actor_dict.csv 重算每条记录的 aliases（纯离线），清掉字典串人带来的他人名字")
	flag.BoolVar(&applyChoices, "apply-choices", false, "把 data/avatar_choices.json 里人工选好的头像直接写进数据库（不联网、秒级），配合 --data 指定要改的库")
	flag.BoolVar(&refreshStored, "refresh-stored", false, "配合 --stash-list+--data：只重抓库里已存的记录（用它们的 StashDB UUID 作清单），不碰清单里还没入库的新人。适合小批量让新字段/简介对存量生效")
	flag.Parse()

	logger := log.New(os.Stdout, "", log.LstdFlags)
	start := time.Now()

	// 四种改写模式互斥：同时开会让「谁覆盖谁」变得不可预测。
	modes := 0
	for _, on := range []bool{backfill, refreshAll, refresh != "", fillMissing} {
		if on {
			modes++
		}
	}
	if modes > 1 {
		logger.Fatal("--backfill / --refresh-all / --refresh / --fill-missing 只能选一个")
	}
	var fillFieldList []string
	fillOrd := actorsync.FillOrderMissing
	if fillMissing {
		var err error
		fillFieldList, err = actorsync.ParseFillFields(fillFields)
		if err != nil {
			logger.Fatalf("解析 --fill-fields 失败: %v", err)
		}
		fillOrd, err = actorsync.ParseFillOrder(fillOrder)
		if err != nil {
			logger.Fatalf("解析 --fill-order 失败: %v", err)
		}
		logger.Printf("缺字段补值模式：%s（排序 %s，跳过 %d 天内试过的）",
			strings.Join(fillFieldList, ", "), fillOrd, fillMinAge)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Hour)
	defer cancel()

	// 用字典重算别名：纯离线，专治别名串人
	if fixAliases {
		if err := runFixAliases(cfg, logger); err != nil {
			logger.Fatalf("重算别名失败: %v", err)
		}
		return
	}

	// 人工选图立即生效：把 choices 里的头像写进数据库，不联网
	if applyChoices {
		if err := runApplyChoices(cfg, logger); err != nil {
			logger.Fatalf("应用选图失败: %v", err)
		}
		return
	}

	// 只做离线补值：不联网、不需要任何 API Key
	if backfill {
		if err := runBackfill(cfg, logger); err != nil {
			logger.Fatalf("离线补值失败: %v", err)
		}
		return
	}

	if cfg.TPDBAPIKey == "" && cfg.JavStashAPIKey == "" && cfg.StashDBAPIKey == "" {
		logger.Fatal("至少要配一个数据源 Key（TPDB / JavStash / StashDB），否则所有演员都会被判成 no_source")
	}

	// ---------- 0. 准备抓取器（清单要读字典，字典在这里加载） ----------
	hc := &http.Client{Timeout: 30 * time.Second}
	fetcher := buildFetcher(cfg, hc, logger)

	// ---------- 1. 读本地库 ----------
	db, err := actorsync.LoadDb(cfg.DataFile)
	if err != nil {
		logger.Fatalf("读取本地库失败: %v", err)
	}
	logger.Printf("本地库：%d 条（%s）", len(db.Actors), cfg.DataFile)

	// ---------- 2. 读待抓清单 ----------
	// 两种模式：
	//   - 默认：清单主体来自工作流 1 产出的字典（它才是演员总表），actors.txt 只作手工追加通道。
	//   - --stash-list：StashDB 欧美模式，清单只来自 UUID 文件，完全不掺日系字典。
	var names []string
	if stashList != "" {
		names, err = actorsync.LoadNamesFile(stashList)
		if err != nil {
			logger.Fatalf("读取 StashDB 清单 %s 失败: %v", stashList, err)
		}
		logger.Printf("StashDB 欧美模式：清单 %d 个 UUID（%s）", len(names), stashList)
		if refreshStored {
			// --refresh-stored：只用库里已存的 StashDB UUID 作清单，
			// 这样 BuildPlan 只会 refresh 存量，不会把清单里还没入库的新人当 new 抓。
			var stored []string
			for _, a := range db.Actors {
				if id := strings.TrimSpace(a.ProviderIDs["StashDB"]); id != "" {
					stored = append(stored, id)
				}
			}
			names = stored
			refreshAll = true // 强制对这些名字走 refresh 分支
			logger.Printf("只重抓库内已存记录：%d 个 UUID", len(names))
		}
	} else if strings.TrimSpace(only) != "" {
		// 只处理指定的人：不走字典全量，避免 limit 把别的新人一起抓了。
		// 名字不在库里的会当新人抓，在库里的走 refresh。
		for _, n := range strings.Split(only, ",") {
			if n = strings.TrimSpace(n); n != "" {
				names = append(names, n)
			}
		}
		logger.Printf("只处理指定演员：%d 个 %v", len(names), names)
	} else {
		names, err = collectNames(fetcher.Dict, cfg.NamesFile, logger)
		if err != nil {
			logger.Fatalf("读取演员清单失败: %v", err)
		}
		logger.Printf("演员清单：%d 个（%s）", len(names), cfg.NamesFile)
	}

	// ---------- 2.5 人工选图结果：网页选的头像优先级最高，抓取时直接套用 ----------
	choices, err := actorsync.LoadChoices(cfg.ChoicesFile)
	if err != nil {
		logger.Printf("⚠️  读取 %s 失败，按空结果继续: %v", cfg.ChoicesFile, err)
		choices = actorsync.NewChoices(cfg.ChoicesFile)
	}
	if len(choices.Choices) > 0 {
		logger.Printf("人工选图库：%d 条（%s）", len(choices.Choices), cfg.ChoicesFile)
	}

	// ---------- 3. 算本轮待抓名单 ----------
	var refreshNames []string
	for _, n := range strings.Split(refresh, ",") {
		if s := strings.TrimSpace(n); s != "" {
			refreshNames = append(refreshNames, s)
		}
	}
	// --refresh 里的人如果压根不在清单里（字典没收录、也没写进 actors.txt，
	// 比如手动新增一个演员），先补进清单再算计划：
	// 库里有记录就走「刷新」，没有就走「新增」。
	// 不补的话 BuildPlan 只遍历清单，手输的名字会被静默忽略。
	if len(refreshNames) > 0 {
		before := len(names)
		names = mergeNames(names, refreshNames)
		if added := len(names) - before; added > 0 {
			logger.Printf("--refresh 额外补进清单 %d 个（字典里没有）", added)
		}
	}
	plan := actorsync.BuildPlanWithFillOrder(db, names, refreshNames, refreshAll, fillFieldList, fillOrd, fillMinAge)
	if fillMissing && fillMinAge > 0 {
		logger.Printf("补字段退避：清单 %d 个里跳过 %d 个（%d 天内试过的，库里共 %d 条带退避）",
			len(names), len(names)-len(plan), fillMinAge, actorsync.CountFillBackoff(db.Actors, time.Now().UTC()))
	}

	stats := actorsync.RunStats{
		StartedAt:   start.UTC().Format(time.RFC3339),
		Picked:      len(plan),
		Source:      "txt",
		SourceCount: len(names),
	}

	if cfg.Limit > 0 && len(plan) > cfg.Limit {
		plan = plan[:cfg.Limit]
		stats.Picked = len(plan)
	}
	if len(plan) == 0 {
		logger.Printf("没有需要处理的演员，退出")
		if !cfg.DryRun {
			writeManifest(logger, cfg, db, stats, map[string]map[string]int{}, start)
		}
		return
	}

	newCount, retryCount, refreshCount, fillCount := 0, 0, 0, 0
	for _, it := range plan {
		switch it.Reason {
		case "new":
			newCount++
		case "retry":
			retryCount++
		case "fill":
			fillCount++
		default:
			refreshCount++
		}
	}
	logger.Printf("本轮待处理 %d 个（新增 %d / 重试 %d / 刷新 %d / 补缺字段 %d）",
		len(plan), newCount, retryCount, refreshCount, fillCount)

	// ---------- 4. 组装 Engine ----------
	// 抓取 → 生成记录 → 用网络头像 这条链路统一走 Engine，
	// 和 --tg-serve 交互服务共用，避免两边行为漂移。
	engine := &actorsync.Engine{
		DB:       db,
		Fetcher:  fetcher,
		Choices:  choices,
		HTTP:     hc,
		DataFile: cfg.DataFile,
		Log:      logger.Printf,
	}

	// ---------- 5. 逐个抓 ----------
	srcStats := map[string]map[string]int{}
	added, updated, failed, kept := 0, 0, 0, 0


	// 并发抓取、串行落库：
	// 网络请求是瓶颈（每个演员要串 5~6 个源），所以抓取开 N 个 worker；
	// 写库和计数留在主 goroutine，避免给 DB 加锁、也保证 review 队列有序。
	concurrency := cfg.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}
	if concurrency > len(plan) {
		concurrency = len(plan)
	}
	logger.Printf("并发抓取：%d", concurrency)

	idxQueue := make(chan int, len(plan))
	for i := range plan {
		idxQueue <- i
	}
	close(idxQueue)

	type fetched struct {
		idx      int
		item     actorsync.PlanItem
		res      *actorsync.FetchResult
		panicked any // 单个源的解析 panic，只跳过这个人，不能拖垮整轮
	}
	results := make(chan fetched, concurrency*2)

	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range idxQueue {
				res, panicked := safeFetch(engine, ctx, plan[idx].Name)
				results <- fetched{idx: idx, item: plan[idx], res: res, panicked: panicked}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	done := 0
	for f := range results {
		prefix := fmt.Sprintf("[%d/%d] %s（%s）", f.idx+1, len(plan), f.item.Name, f.item.Reason)
		if f.panicked != nil {
			failed++
			logger.Printf("%s → 抓取 panic，已跳过（不动库里的旧数据）: %v", prefix, f.panicked)
			continue
		}
		if len(f.item.Missing) > 0 {
			prefix += fmt.Sprintf("（缺 %s）", strings.Join(f.item.Missing, ","))
		}

		opts := actorsync.ProcessOptions{NoDBWrite: cfg.DryRun}
		if f.item.Reason == "fill" {
			opts.FillFields = fillFieldList
			opts.KeepOnFailure = true
		}
		out, perr := engine.ApplyPhase(ctx, f.item.Name, f.res, opts)
		if perr != nil {
			logger.Printf("%s → 处理失败: %v", prefix, perr)
			failed++
			continue
		}
		actor := out.Actor
		// 补字段模式：记下「这轮试过了」，--fill-min-age 靠它把队列往后推。
		// 只给 ok/partial 打标记——failed/no_source 的 retry_after 有自己的退避语义。
		// 注意 Upsert 是值拷贝（*old = *a），改 out.Actor 不会落到库里，必须按 key 取一次。
		if fillMissing && fillMinAge > 0 && !cfg.DryRun && actor != nil &&
			(actor.Status == actorsync.StatusOK || actor.Status == actorsync.StatusPartial) {
			if cur := db.FindByKey(actor.Key); cur != nil {
				cur.RetryAfter = actorsync.StrPtr(time.Now().UTC().AddDate(0, 0, fillMinAge).Format(time.RFC3339))
			}
		}
		extra := ""
		if len(out.Filled) > 0 {
			extra += " | 补: " + strings.Join(out.Filled, ",")
		}
		if out.Kept {
			extra += "（保留旧值）"
		}

		countSources(srcStats, f.res.Sources)

		if cfg.DryRun {
			logger.Printf("%s → %s | %s | %s%s", prefix, actor.Status, f.res.Summary(), out.AvatarNote, extra)
			continue
		}

		if out.Kept {
			kept++
		} else if out.Added {
			added++
		} else {
			updated++
		}
		if actor.Status == actorsync.StatusFailed {
			failed++
		}

		logger.Printf("%s → %s | %s | %s%s", prefix, actor.Status, f.res.Summary(), out.AvatarNote, extra)

		// 每 20 个落盘一次，中途挂掉也不丢进度
		done++
		if done%20 == 0 {
			if err := db.Save(cfg.DataFile); err != nil {
				logger.Printf("⚠️  中途保存失败: %v", err)
			}
		}
	}

	stats.Added = added
	stats.Updated = updated
	stats.Failed = failed


	// ---------- 6. 收尾 ----------
	if cfg.DryRun {
		logger.Printf("dry-run 结束：处理 %d 个，未写本地文件", len(plan))
		return
	}
	// 存量自愈：出生地补国家、罩杯进标签、清掉误存成 UUID 的 name_original。
	// 都是幂等纯离线操作，放在每轮收尾，老库不必专门跑一次 backfill 也能对齐口径。
	placeFixed, cupFixed, uuidFixed := 0, 0, 0
	for _, a := range db.Actors {
		if actorsync.QualifyActorBirthPlace(a) {
			placeFixed++
		}
		if actorsync.EnsureActorCupTag(a) {
			cupFixed++
		}
		if actorsync.ClearUUIDOriginal(a) {
			uuidFixed++
		}
	}
	if uuidFixed > 0 {
		logger.Printf("清理 UUID 原名：%d 条（name_original 误存成 StashDB ID）", uuidFixed)
	}
	if placeFixed > 0 {
		logger.Printf("出生地补国家：%d 条（都道府县级 → 「日本·东京都」）", placeFixed)
	}
	if cupFixed > 0 {
		logger.Printf("罩杯进标签：%d 条（如「E罩杯」）", cupFixed)
	}
	// 别名串人：字典里同一个别名被记到两个演员名下，经「共享别名=同一人」传播后，
	// 一个人的 aliases 会混进别人（甚至几十个）的名字。这里剔除「等于库内其他演员名」的别名。
	taken := make(map[string]bool, len(db.Actors)*2)
	for _, a := range db.Actors {
		if n := strings.TrimSpace(a.Name); n != "" {
			taken[actorsync.NormalizeName(n)] = true
		}
		if a.NameOriginal != nil {
			if n := strings.TrimSpace(*a.NameOriginal); n != "" {
				taken[actorsync.NormalizeName(n)] = true
			}
		}
	}
	aliasFixed := 0
	for _, a := range db.Actors {
		self := map[string]bool{actorsync.NormalizeName(a.Name): true}
		if a.NameOriginal != nil {
			self[actorsync.NormalizeName(*a.NameOriginal)] = true
		}
		if actorsync.SanitizeAliases(a, taken, self) {
			aliasFixed++
		}
	}
	if aliasFixed > 0 {
		logger.Printf("清理串人别名：%d 条（别名其实是别的演员）", aliasFixed)
	}

	// 同一段简介挂在多人身上 = 匹配串号（dramaface 短 slug 撞名），
	// 先清空，等下一轮按修好的匹配重抓，别把别人简介推给 Emby。
	if n := actorsync.PurgeSharedBios(db.Actors); n > 0 {
		logger.Printf("清理串号简介：%d 条（同一段文字挂在多人身上，已清空待重抓）", n)
	}
	// 数据质量自愈：主键串号 + 重复记录合并。都是幂等纯离线操作。
	// 合并只动「生日/身高/出道年/JavStash ID 都不冲突」的真重复；
	// 生日身高都不同的两个人（字典混并的受害者）绝不合并，留档待人工核对。
	if n := actorsync.FixKeyProviderMismatch(db.Actors); n > 0 {
		logger.Printf("修主键串号：%d 条（key 与 JavStash ID 矛盾）", n)
	}
	if merged, removed := func() (int, int) {
		var g, r int
		db.Actors, g, r = actorsync.MergeDuplicateActors(db.Actors)
		return g, r
	}(); merged > 0 {
		logger.Printf("合并重复记录：%d 组、移除 %d 条（身份锚点完全一致）", merged, removed)
	}
	if err := db.Save(cfg.DataFile); err != nil {
		logger.Fatalf("保存 %s 失败: %v", cfg.DataFile, err)
	}
	// jsonl 是真源，再派生一份 actors.json 给不认 jsonl 的下游
	if actorsync.IsJSONLPath(cfg.DataFile) {
		jsonPath := strings.TrimSuffix(cfg.DataFile, ".jsonl") + ".json"
		if err := db.ExportJSON(jsonPath); err != nil {
			logger.Printf("⚠️  派生 %s 失败: %v", jsonPath, err)
		} else {
			logger.Printf("已派生 %s", jsonPath)
		}
	}
	writeManifest(logger, cfg, db, stats, srcStats, start)
	if !noXlsx {
		if err := actorsync.ExportXLSX(cfg.XlsxFile, db); err != nil {
			logger.Printf("⚠️  导出 Excel 失败: %v", err)
		} else {
			logger.Printf("Excel 已导出：%s", cfg.XlsxFile)
		}
	}
	logger.Printf("完成：库内 %d 条，新增 %d，更新 %d，保留 %d，失败 %d，用时 %s",
		len(db.Actors), added, updated, kept, failed, time.Since(start).Round(time.Second))
}

// safeFetch 把单个演员的抓取 panic 拦在 worker 内。
// 任何一个数据源的 HTML 解析出错都不该让两万条的全量任务整体崩掉；
// 主循环收到 panicked != nil 时只跳过这个人，不动库里的旧数据。
func safeFetch(e *actorsync.Engine, ctx context.Context, name string) (res *actorsync.FetchResult, panicked any) {
	defer func() { panicked = recover() }()
	return e.FetchPhase(ctx, name), nil
}

// runBackfillBirthday 用 MDCx 离线档案给库里空着的生日补值。
//
// 为什么要单独一个命令：抓取侧的兜底只在 Fetch 里生效，而 BuildPlan 只挑
// 「库里没有 / failed / no_source / 手动 refresh」的人，已经 ok 的记录不会重抓。
// 存量两万条想套上兜底，只能靠这个离线命令——秒级完成，不用再烧一轮 API。
//
// 三条规则：
//   - 已有生日一律不动（JavStash 是权威）
//   - 旧记录有生日但没标来源的，补标 javstash（那时候只有这一个来源）
//   - 只给 ok/partial 的空生日补 MDCx 值，并标 mdcx
//
// runFixAliases 用中文字典重算每条记录的 aliases（不联网）。
//
// 字典里同一个别名常被记到两位演员名下，旧版照单全收并跨人传播，
// 导致一条记录能带上几十上百个别人的名字。字典侧已加了冲突检测与繁简归一，
// 这个命令负责把存量记录按新规则重算一遍：
//   - 以 name_original 为准查字典，取该人「唯一归属」的别名集
//   - 丢掉不在该集合里的旧别名（那多半是串来的）
// 字典查不到的记录（欧美为主）原样保留。
func runFixAliases(cfg *Config, logger *log.Logger) error {
	dict, err := actorsync.LoadDict(cfg.DictFile)
	if err != nil {
		return fmt.Errorf("读取字典失败: %w", err)
	}
	db, err := actorsync.LoadDb(cfg.DataFile)
	if err != nil {
		return fmt.Errorf("读取本地库失败: %w", err)
	}
	fixed, skipped := 0, 0
	for _, a := range db.Actors {
		base := ""
		if a.NameOriginal != nil {
			base = strings.TrimSpace(*a.NameOriginal)
		}
		if base == "" {
			base = strings.TrimSpace(a.Name)
		}
		al := dict.AllAliases(base)
		if len(al) == 0 {
			// 原名常带消歧后缀：倉持茜(2015)、小島みなみ（元xxx）。
			// 去掉括号再查一次，否则这些记录会跳过清理、留着旧的串人别名。
			if i := strings.IndexAny(base, "(（"); i > 0 {
				if al2 := dict.AllAliases(strings.TrimSpace(base[:i])); len(al2) > 0 {
					al = al2
				}
			}
		}
		if len(al) == 0 {
			skipped++
			continue
		}
		// 字典给的集合就是这个人该有的别名；自己的名字不算别名。
		self := map[string]bool{
			actorsync.NormalizeName(a.Name):  true,
			actorsync.NormalizeName(base):    true,
		}
		if a.NameOriginal != nil {
			self[actorsync.NormalizeName(*a.NameOriginal)] = true
		}
		clean := make([]string, 0, len(al))
		seen := map[string]bool{}
		for _, v := range al {
			k := actorsync.NormalizeName(v)
			if k == "" || self[k] || seen[k] {
				continue
			}
			seen[k] = true
			clean = append(clean, v)
		}
		if len(clean) != len(a.Aliases) {
			a.Aliases = clean
			fixed++
		}
	}
	// 再走一遍「别名其实是别人名字」的兜底：字典的并查集会把共享别名的
	// 多位演员归成一人（MDCx 映射本身就是链式的），光靠字典重算清不干净。
	taken := make(map[string]bool, len(db.Actors)*2)
	for _, a := range db.Actors {
		if n := strings.TrimSpace(a.Name); n != "" {
			taken[actorsync.NormalizeName(n)] = true
		}
		if a.NameOriginal != nil {
			if n := strings.TrimSpace(*a.NameOriginal); n != "" {
				taken[actorsync.NormalizeName(n)] = true
			}
		}
	}
	for _, a := range db.Actors {
		self := map[string]bool{actorsync.NormalizeName(a.Name): true}
		if a.NameOriginal != nil {
			self[actorsync.NormalizeName(*a.NameOriginal)] = true
		}
		if actorsync.SanitizeAliases(a, taken, self) {
			fixed++
		}
	}
	logger.Printf("重算别名：更新 %d 条，字典查不到跳过 %d 条", fixed, skipped)
	if fixed == 0 || cfg.DryRun {
		return nil
	}
	if err := db.Save(cfg.DataFile); err != nil {
		return fmt.Errorf("保存 %s 失败: %w", cfg.DataFile, err)
	}
	if actorsync.IsJSONLPath(cfg.DataFile) {
		jsonPath := strings.TrimSuffix(cfg.DataFile, ".jsonl") + ".json"
		if err := db.ExportJSON(jsonPath); err != nil {
			logger.Printf("⚠️  派生 %s 失败: %v", jsonPath, err)
		}
	}
	logger.Printf("已写回 %s", cfg.DataFile)
	return nil
}

// runApplyChoices 把人工选好的头像（data/avatar_choices.json）直接写进数据库。
//
// 为什么需要它：choices 原本只在「该演员被重新抓取」时才应用，所以网页选完图后
// 头像要等下一轮 refresh 才变——用户看到的是「提交了但页面没变」。
// 这个命令跳过抓取，直接改 avatar 字段；幂等，重复跑无副作用。
func runApplyChoices(cfg *Config, logger *log.Logger) error {
	choices, err := actorsync.LoadChoices(cfg.ChoicesFile)
	if err != nil {
		return fmt.Errorf("读取 %s 失败: %w", cfg.ChoicesFile, err)
	}
	if len(choices.Choices) == 0 {
		logger.Printf("choices 为空，无事可做（%s）", cfg.ChoicesFile)
		return nil
	}
	db, err := actorsync.LoadDb(cfg.DataFile)
	if err != nil {
		return fmt.Errorf("读取本地库失败: %w", err)
	}
	engine := &actorsync.Engine{DB: db, Choices: choices, DataFile: cfg.DataFile}
	logger.Printf("本地库 %d 条 / 人工选图 %d 条（%s）", len(db.Actors), len(choices.Choices), cfg.ChoicesFile)

	applied, missing := 0, 0
	for key := range choices.Choices {
		url, ok := choices.Get(key)
		if !ok {
			continue
		}
		actor, note, err := engine.ApplyChoice(context.Background(), key, url)
		if err != nil {
			missing++ // 这个库里没有该记录（比如日系库没有 stashdb:xxx），跳过不算错
			continue
		}
		applied++
		logger.Printf("  %s → %s", actor.Name, note)
	}
	logger.Printf("应用结果：生效 %d 条，库里没有 %d 条", applied, missing)
	if applied == 0 || cfg.DryRun {
		return nil
	}
	if err := db.Save(cfg.DataFile); err != nil {
		return fmt.Errorf("保存 %s 失败: %w", cfg.DataFile, err)
	}
	if actorsync.IsJSONLPath(cfg.DataFile) {
		jsonPath := strings.TrimSuffix(cfg.DataFile, ".jsonl") + ".json"
		if err := db.ExportJSON(jsonPath); err != nil {
			logger.Printf("⚠️  派生 %s 失败: %v", jsonPath, err)
		}
	}
	logger.Printf("已写回 %s", cfg.DataFile)
	return nil
}

// runBackfill 用 MDCx 离线档案给库里已有的记录补空字段。
//
// 为什么需要它：`BuildPlan` 只挑 new / failed / no_source / refresh，库里已经 ok 的
// 两万条永远不会重抓，所以抓取侧新增的字段（生日兜底、三围）对存量数据不生效。
// 而这些字段 MDCx 本地就有，重抓 21,293 人要 12 小时，离线补只要几秒。
//
// 只填空位，绝不覆盖：JavStash 的生日、TPDB 的三围都保留原值。
func runBackfill(cfg *Config, logger *log.Logger) error {
	if cfg.MDCxCSV == "" {
		return fmt.Errorf("缺少 MDCX_CSV，先跑 scripts/export_profiles.py 导出档案")
	}
	mdcx, err := actorsync.LoadMDCxCSV(cfg.MDCxCSV)
	if err != nil {
		return fmt.Errorf("读 MDCx 档案失败: %w", err)
	}
	if mdcx.Size() == 0 {
		return fmt.Errorf("%s 里没有演员档案", cfg.MDCxCSV)
	}
	db, err := actorsync.LoadDb(cfg.DataFile)
	if err != nil {
		return fmt.Errorf("读本地库失败: %w", err)
	}
	logger.Printf("本地库 %d 条 / MDCx 档案 %d 人（%s）", len(db.Actors), mdcx.Size(), cfg.MDCxCSV)

	// 字典用于给存量补中文别名：同一个人在字典里可能有多个中文名
	// （如「桥本有菜」/「新有菜」都指向 橋本ありな），抓取时只取一个当主名，
	// 其余只存在字典里。这里把它们补进 aliases，Emby 用旧名也能命中。
	dict, err := actorsync.LoadDict(cfg.DictFile)
	if err != nil {
		return fmt.Errorf("读字典失败: %w", err)
	}
	if local, err2 := actorsync.LoadDict(cfg.DictLocalFile); err2 == nil && local.Size() > 0 {
		dict.Merge(local)
	}
	logger.Printf("字典 %d 条别名（%s）", dict.Size(), cfg.DictFile)

	var fakeDate, unitTag, upgraded int
	var nBirth, nMeas, nTags, nHeight, nCup, nCareer, nPlace, nAlias, noMatch, nCupTag int
	for _, a := range db.Actors {
		if a == nil {
			continue
		}
		// 老库的第一段可能只是胸围（44-25-39）。如果 MDCx 有罩杯，可以升级成
		// 「底围+杯」（36J-25-39），也就是欧美内衣的标法。已经带字母的
		// （34E-21-31，TPDB 原文）本身就是标准写法，保持不动。
		hasBandCup := false
		if s := actorsync.StrVal(a.Measurements); s != "" {
			first := strings.SplitN(s, "-", 2)[0]
			hasBandCup = strings.IndexFunc(first, unicode.IsLetter) >= 0
		}
		// 老库没有 measurements_unit：那时候有三围只可能来自 TPDB（英寸）
		if actorsync.StrVal(a.Measurements) != "" && actorsync.StrVal(a.MeasurementsUnit) == "" {
			a.MeasurementsUnit = actorsync.StrPtr("in")
			unitTag++
		}
		// 老库没有 birth_date_source，那时候的生日只可能来自 JavStash
		if actorsync.StrVal(a.BirthDate) != "" && actorsync.StrVal(a.BirthDateSource) == "" {
			a.BirthDateSource = actorsync.StrPtr("javstash")
			fakeDate++
		}
		// skipped / no_source / failed 不补：它们不进下游，补了也没人看
		if !a.Exportable() {
			continue
		}

		// 罩杯进标签。不依赖 MDCx——cup_size 和三围库里本来就有，
		// 没罩杯的从「34E-24-35」首段反推。放在 MDCx 查库之前，
		// 免得 MDCx 撞不上的人被 continue 掉、漏掉标签。
		if actorsync.EnsureActorCupTag(a) {
			nCupTag++
		}

		// 中文名 → 日文原名 → 别名，逐个试（MDCx 索引里三种都可能有）
		names := []string{a.Name}
		if v := actorsync.StrVal(a.NameOriginal); v != "" {
			names = append(names, v)
		}
		names = append(names, a.Aliases...)

		// 用字典给存量补中文别名。字典里同一个日文名可能对应多个中文名，
		// 抓取时只有一个能当主名（如「新有菜」），其余（「桥本有菜」）此前从未
		// 进库。这里按 name/原名/现有别名反查回日文名，把全部别名并进来，
		// 按规范化去重，Emby 用旧名就能命中。
		if dict.Size() > 0 {
			before := len(a.Aliases)
			// 主名/原名不放进 aliases：它们本来就能匹配到，重复只会让表格变脏。
			selfNames := map[string]bool{actorsync.NormalizeName(a.Name): true}
			if v := actorsync.StrVal(a.NameOriginal); v != "" {
				selfNames[actorsync.NormalizeName(v)] = true
			}
			seen := map[string]bool{}
			for _, v := range a.Aliases {
				seen[actorsync.NormalizeName(v)] = true
			}
			for _, n := range names {
				if strings.TrimSpace(n) == "" {
					continue
				}
				for _, v := range dict.AllAliases(n) {
					k := actorsync.NormalizeName(v)
					if k == "" || seen[k] || selfNames[k] {
						continue
					}
					seen[k] = true
					a.Aliases = append(a.Aliases, v)
				}
			}
			if len(a.Aliases) > before {
				nAlias++
			}
		}

		var p *actorsync.MDCxProfile
		for _, n := range names {
			if strings.TrimSpace(n) == "" {
				continue
			}
			if got := mdcx.Lookup(n); got != nil {
				p = got
				break
			}
		}
		if p == nil {
			noMatch++
			continue
		}

		if actorsync.StrVal(a.BirthDate) == "" && p.Birthday != "" {
			a.BirthDate = actorsync.StrPtr(p.Birthday)
			a.BirthDateSource = actorsync.StrPtr("mdcx")
			nBirth++
		}
		if !hasBandCup {
			if s := actorsync.MeasurementsInches(p.Bust, p.Waist, p.Hip, p.Cup); s != "" {
				if actorsync.StrVal(a.Measurements) != s {
					if actorsync.StrVal(a.Measurements) != "" {
						upgraded++
					} else {
						nMeas++
					}
					a.Measurements = actorsync.StrPtr(s)
					a.MeasurementsUnit = actorsync.StrPtr("in")
				}
			}
		}
		if len(a.Tags) == 0 && len(p.Tags) > 0 {
			a.Tags = p.Tags
			nTags++
		}
		if a.HeightCm == nil && p.Height > 0 {
			a.HeightCm = actorsync.IntPtr(p.Height)
			nHeight++
		}
		if actorsync.StrVal(a.CupSize) == "" && p.Cup != "" {
			a.CupSize = actorsync.StrPtr(p.Cup)
			nCup++
		}
		if a.CareerStart == nil && p.CareerStart > 0 {
			a.CareerStart = actorsync.IntPtr(p.CareerStart)
			nCareer++
		}
		if actorsync.StrVal(a.BirthPlace) == "" && p.BirthPlace != "" {
			// 和在线抓取保持同一口径：都道府县级补上国家，写成「日本·东京都」
			a.BirthPlace = actorsync.StrPtr(actorsync.QualifyBirthPlace(p.BirthPlace, p.Country))
			if actorsync.StrVal(a.Country) == "" && p.Country != "" {
				a.Country = actorsync.StrPtr(p.Country)
			}
			nPlace++
		}
	}

	// 出生地补国家：老库里只存了「东京都」，下游（Emby ProductionLocations）
	// 看不出是哪国。这一步纯离线、幂等，跑一次 backfill 就能把存量改成
	// 「日本·东京都」，不必为了一个字段重抓两万条。
	nPlaceFix := 0
	for _, a := range db.Actors {
		if actorsync.QualifyActorBirthPlace(a) {
			nPlaceFix++
		}
	}

	logger.Printf("补标来源：三围单位 %d 条、生日来源 %d 条；三围升级成「底围+罩杯」%d 条",
		unitTag, fakeDate, upgraded)
	logger.Printf("补空字段：生日 %d、三围 %d、标签 %d、身高 %d、罩杯 %d、出道年 %d、出生地 %d（MDCx 查不到 %d 条）",
		nBirth, nMeas, nTags, nHeight, nCup, nCareer, nPlace, noMatch)
	logger.Printf("补中文别名：%d 条（字典里的旧名/异名，让 Emby 按旧名也能命中）", nAlias)
	logger.Printf("出生地补国家：%d 条（都道府县级 → 「日本·东京都」）", nPlaceFix)
	logger.Printf("罩杯进标签：%d 条（如「E罩杯」）", nCupTag)

	nBioPurged := actorsync.PurgeSharedBios(db.Actors)
	if nBioPurged > 0 {
		logger.Printf("清理串号简介：%d 条（同一段文字挂在多人身上，已清空待重抓）", nBioPurged)
	}

	// 数据质量自愈：主键串号 + 重复记录合并（幂等，只并身份锚点一致的真重复）。
	nKeyFix := actorsync.FixKeyProviderMismatch(db.Actors)
	if nKeyFix > 0 {
		logger.Printf("修主键串号：%d 条（key 与 JavStash ID 矛盾）", nKeyFix)
	}
	nMerge, nMerged := 0, 0
	db.Actors, nMerge, nMerged = actorsync.MergeDuplicateActors(db.Actors)
	if nMerge > 0 {
		logger.Printf("合并重复记录：%d 组、移除 %d 条（身份锚点完全一致）", nMerge, nMerged)
	}

	total := nBirth + nMeas + nTags + nHeight + nCup + nCareer + nPlace + nAlias + unitTag + fakeDate + upgraded + nPlaceFix + nCupTag + nBioPurged + nKeyFix + nMerged
	if total == 0 {
		logger.Printf("字段没有需要补的改动，仍重新派生 actors.json")
	}
	if cfg.DryRun {
		logger.Printf("dry-run：不写文件")
		return nil
	}
	// 即使字段一个没补，也要重新派生 json：Exportable() 的过滤规则可能变了
	// （比如把老字典的下划线名字挡在下游），只在 jsonl 有变化时才写它。
	if total > 0 {
		if err := db.Save(cfg.DataFile); err != nil {
			return fmt.Errorf("保存 %s 失败: %w", cfg.DataFile, err)
		}
		logger.Printf("已写回 %s", cfg.DataFile)
	}
	if actorsync.IsJSONLPath(cfg.DataFile) {
		jsonPath := strings.TrimSuffix(cfg.DataFile, ".jsonl") + ".json"
		if err := db.ExportJSON(jsonPath); err != nil {
			return fmt.Errorf("派生 %s 失败: %w", jsonPath, err)
		}
		logger.Printf("已派生 %s", jsonPath)
	}
	return nil
}

func mergeNames(names, extra []string) []string {
	seen := make(map[string]bool, len(names)+len(extra))
	for _, n := range names {
		seen[actorsync.NormalizeName(n)] = true
	}
	for _, n := range extra {
		k := actorsync.NormalizeName(n)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		names = append(names, n)
	}
	return names
}

// collectNames 组装本轮待抓清单。
//
// 主体是工作流 1 产出的字典（actor_dict.csv 里的全部日文名，也就是演员总表），
// actors.txt 只作手工追加通道——留空、甚至文件不存在都不影响。
func collectNames(dict *actorsync.Dict, txtPath string, logger *log.Logger) ([]string, error) {
	var names []string
	seen := map[string]bool{}
	add := func(n string) {
		n = strings.TrimSpace(n)
		if n == "" {
			return
		}
		k := actorsync.NormalizeName(n)
		if seen[k] {
			return
		}
		seen[k] = true
		names = append(names, n)
	}

	fromDict := 0
	if dict != nil {
		for _, jp := range dict.Actors() {
			before := len(names)
			add(jp)
			if len(names) > before {
				fromDict++
			}
		}
	}
	fromTxt := 0
	if txtPath != "" {
		if manual, err := actorsync.LoadNamesFile(txtPath); err == nil {
			for _, n := range manual {
				before := len(names)
				add(n)
				if len(names) > before {
					fromTxt++
				}
			}
		} else if !os.IsNotExist(err) {
			logger.Printf("⚠️  读取 %s 失败（忽略）: %v", txtPath, err)
		}
	}
	logger.Printf("清单来源：字典 %d 个 + 手工 %d 个", fromDict, fromTxt)

	if len(names) == 0 {
		return nil, fmt.Errorf("清单为空：字典和 %s 都没有内容", txtPath)
	}
	return names, nil
}

// buildFetcher 组装所有数据源，没配 Key 的源直接不挂上，Fetch 会自动跳过。
func buildFetcher(cfg *Config, hc *http.Client, logger *log.Logger) *actorsync.Fetcher {
	fetcher := actorsync.NewFetcher(hc)
	fetcher.WikiEmail = cfg.WikiEmail
	fetcher.Verbose = cfg.Verbose
	if cfg.TPDBAPIKey != "" {
		fetcher.TPDB = actorsync.NewTPDBClient(cfg.TPDBEndpoint, cfg.TPDBAPIKey)
	}
	if cfg.JavStashAPIKey != "" {
		fetcher.JavStash = actorsync.NewStashBoxClient("javstash", cfg.JavStashEndpoint, cfg.JavStashAPIKey)
	}
	if cfg.StashDBAPIKey != "" {
		fetcher.StashDB = actorsync.NewStashBoxClient("stashdb", cfg.StashDBEndpoint, cfg.StashDBAPIKey)
	}
	// 离线档案：结构化字段的地基（MDCx）
	if cfg.MDCxCSV != "" {
		if db, err := actorsync.LoadMDCxCSV(cfg.MDCxCSV); err != nil {
			logger.Printf("⚠️  读取 MDCx 档案失败（不影响主流程）: %v", err)
		} else if db.Size() > 0 {
			fetcher.MDCx = db
			logger.Printf("MDCx 档案：%d 人（%s）", db.Size(), cfg.MDCxCSV)
		}
	}
	// 头像库：6MB 索引，只在显式开启时拉
	if cfg.Gfriends {
		var (
			g   *actorsync.Gfriends
			err error
		)
		if cfg.GfriendsIndex != "" {
			g, err = actorsync.LoadGfriendsFile(cfg.GfriendsIndex)
		} else {
			g, err = actorsync.LoadGfriends(context.Background(), hc)
		}
		if err != nil {
			logger.Printf("⚠️  gfriends 索引加载失败，头像退到数据源原图: %v", err)
		} else {
			fetcher.Gfriends = g
			logger.Printf("gfriends 索引：%d 张图", g.Size())
		}
	}
	if cfg.DramaFace {
		fetcher.DramaFace = actorsync.NewDramaFaceClient(hc)
	}
	if cfg.Yinrenlu {
		fetcher.Yinrenlu = actorsync.NewYinrenluClient(hc)
	}
	if cfg.Cinewho {
		fetcher.Cinewho = actorsync.NewCinewhoClient(hc)
	}
	if cfg.IdolDB {
		fetcher.IdolDB = actorsync.NewIdolDBClient(hc)
	}
	if cfg.WikiEN {
		fetcher.WikiEN = actorsync.NewWikiENClient(hc, cfg.WikiEmail)
	}
	if cfg.CastWiki {
		fetcher.CastWiki = actorsync.NewCastWikiClient(hc)
	}
	if cfg.TheActorBase {
		fetcher.TheActorBase = actorsync.NewTheActorBaseClient(hc)
	}

	dict, err := actorsync.LoadDict(cfg.DictFile)
	if err != nil {
		logger.Printf("⚠️  读取字典失败（不影响主流程）: %v", err)
	} else if dict.Size() > 0 {
		logger.Printf("中文名字典：%d 条（%s）", dict.Size(), cfg.DictFile)
	} else {
		logger.Printf("提示：未找到中文名字典 %s，中文名可能搜不到日系数据源", cfg.DictFile)
	}
	// 补充字典：手工维护，覆盖主字典里的同名条目
	if local, err := actorsync.LoadDict(cfg.DictLocalFile); err != nil {
		logger.Printf("⚠️  读取补充字典失败: %v", err)
	} else if local.Size() > 0 {
		dict.Merge(local)
		logger.Printf("补充字典：%d 条（%s），合计 %d 条", local.Size(), cfg.DictLocalFile, dict.Size())
	}
	fetcher.Dict = dict
	return fetcher
}

//
// 注意：同一个 bot token 只能有一个 getUpdates 客户端。跑这个服务时，
// 批量同步那边要把 ACTORS_REVIEW_MAX 设成 0，否则两边会抢 update（409 Conflict）。
func writeManifest(logger *log.Logger, cfg *Config, db *actorsync.Db, stats actorsync.RunStats, srcStats map[string]map[string]int, start time.Time) {
	stats.DurationSec = int(time.Since(start).Seconds())
	m := actorsync.BuildManifest(db, stats, srcStats)
	if err := actorsync.SaveManifest(cfg.ManifestFile, m); err != nil {
		logger.Printf("⚠️  写入 manifest 失败: %v", err)
		return
	}
	if stats.Picked > 0 {
		logger.Printf("manifest 已更新：%s", cfg.ManifestFile)
	}
}

func countSources(agg map[string]map[string]int, sources map[string]bool) {
	for name, ok := range sources {
		if agg[name] == nil {
			agg[name] = map[string]int{"ok": 0, "miss": 0}
		}
		if ok {
			agg[name]["ok"]++
		} else {
			agg[name]["miss"]++
		}
	}
}
