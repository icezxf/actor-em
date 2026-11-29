# actor-em

给 Emby 用的演员元数据库：日系（MDCx + JavStash）与欧美（StashDB）两套数据各自抓取，
再合并成一份 **最终数据库 `actors_all.jsonl` / `actors_all.json`**。演员资料补齐到 Emby 的
12 项标准（生日/出生地/身高/三围/罩杯/出道年/标签/简介/头像/主页/来源 ID）。
不依赖媒体服务器，也不需要数据库。

> **最终数据库：`actors_all.jsonl`（真源，约 8 万条）/ `actors_all.json`（消费方用，只含 ok/partial）。**
> 日系 `actors.jsonl` 与欧美 `actors_eu.jsonl` 是两套源库；`actors_all.*` 是每日合并出来的总库。
> 想接 Emby / 下游程序，读 `actors_all.json` 即可。

```
基础数据（每周一）
  amane 映射表 XML ─┐
  MDCx actor-mapping┴─> actor_dict.csv（68k 别名 / 21k 演员）
  MDCx profile ──────> mdcx_profiles.csv（2 万行宽表）

每日全链路（pipeline.yml，02:00 UTC 起，按依赖顺序串行）
  base-db（周一）→ 日系 actor-sync → 欧美 actor-sync-stashdb
    → 人气排名（周一）→ 候选头像（周一）→ merge-actors → pages

  日系：actor_dict.csv → MDCx + JavStash（生日权威）+ TPDB + 维基/中文站 + gfriends + 英文维基
        → actors.jsonl（19,113 条）
  欧美：StashDB 全量 UUID 清单 → StashDB（主力）+ TPDB + JavStash 兜底 + 英文维基
        → actors_eu.jsonl（61,014 条）
  合并：两者按 key 并集、冲突以日系为准 → actors_all.jsonl（约 80,112 条）★最终库
  静态站：两套数据合并展示，数据 AES-GCM 加密，密码解锁（icezxf.github.io/actor-em）
```

字段从哪个源来、优先级怎么排、怎么落成 Emby 的 `person.nfo`，见
[`docs/actor-fields.md`](docs/actor-fields.md)——**那份是字段口径的唯一权威**，本 README 只讲怎么跑。

## 工作流

| 工作流 | 职责 | 触发 | 产物 |
|---|---|---|---|
| `pipeline.yml` | **总调度**：按依赖顺序串行触发下面所有步骤 | 每天 02:00 UTC + 手动 | — |
| `base-db.yml` | amane + MDCx 映射表 → 中文字典；MDCx 两库 → 宽表 | 仅 pipeline（周一）+ 手动 | `actor_dict.csv`、`mdcx_profiles.csv`、`data/base_sources.json` |
| `actor-sync.yml` | 日系多源刮削 → 落库 → 派生 | pipeline（每天）+ 手动（含 `--refresh` 单演员） | `actors.jsonl`、`actors.json`、`actors.manifest.json` |
| `actor-add.yml` | **单独新增/刷新一个日系演员**（只填名字） | 手动 | 同上（更新日系库） |
| `actor-sync-stashdb.yml` | StashDB 全量清单 → 欧美多源刮削 → 落库 | pipeline（每天）+ 手动 | `actors_eu.jsonl`、`actors_eu.json`、`actors_eu.manifest.json` |
| `update-popularity.yml` | JavStash/StashDB 人气排名 → 写进两库 | pipeline（周一）+ 手动 | `data/popularity_*.json`、`popularity_rank` 字段 |
| `build-avatar-index.yml` | 两站候选头像 → 分片索引 | pipeline（周一）+ 手动 | `data/avatars_stash/`、`data/avatars_jav/` |
| `merge-actors.yml` | 日系 + 欧美合并（冲突以日系为准） | pipeline（每天）+ 手动 | **`actors_all.jsonl` / `.json` / `.manifest.json`（最终库）** |
| `avatar-pick.yml` | 静态站「换头像」→ 写回数据库 → 重建 | Worker 派发（`repository_dispatch`）+ issue | 更新 `avatar_choices.json` + 两库 |
| `pages.yml` | 合并两套数据 → 静态站 → AES-GCM 加密 → Pages | pipeline 末尾 + 各数据更新 + 手动 | Pages（`site/` 不入库，数据全部 `.enc`） |

`base-db` 是**前置条件**：它没跑过，`actor-sync` 会在「Check dictionary」那步直接失败。

单独加演员：
```bash
gh workflow run actor-add.yml --repo icezxf/actor-em -f name="小凑四叶"
```

增量都靠指纹，不变就不提交：

- amane：HTTP `ETag`，304 直接复用旧文件
- MDCx：比对 Release asset 的 `digest`（sha256）
- 两源都没变 → `exit 0`，不产生空提交

> alist / nfo 扫描链路（`build-actor-list.yml`、`--scan-nfo`、`ALIST_*`）已**整体移除**；
> 日系清单来自 `actor_dict.csv`，欧美清单来自 `actors_stashdb.txt`（StashDB 分页 UUID），
> 头像用数据源直链、不经 alist 转存。

## 产物

| 文件 | 说明 | 谁写 |
|---|---|---|
| **`actors_all.jsonl`** | **★最终数据库（真源）**：日系 + 欧美并集，按 key 去重；一行一个演员 | `merge-actors.yml` |
| **`actors_all.json`** | **★最终数据库（消费方用）**：`{schema_version, generated_at, count, actors[]}`，只含 `ok`/`partial` | `merge-actors.yml` |
| `actors_all.manifest.json` | 最终库健康度：状态分布、来源构成 | `merge-actors.yml` |
| `actors.jsonl` / `actors.json` | 日系源库（19,113 条），Emby 中文名优先 | `actor-sync.yml` |
| `actors_eu.jsonl` / `actors_eu.json` | 欧美源库（61,014 条），StashDB 为主 | `actor-sync-stashdb.yml` |
| `actors.manifest.json` / `actors_eu.manifest.json` | 各源库健康度快照 | 各自 sync |
| `actors.xlsx` | 日系只读表格，走 artifact（90 天），不入仓库 | `actor-sync.yml` |
| `actor_dict.csv` | 中文字典：`别名,日文名,中文名,来源`（68k 别名 / 21k 演员） | `base-db.yml` |
| `mdcx_profiles.csv` | MDCx 宽表（约 4MB / 2 万行），根目录可直接查 | `base-db.yml` |
| `data/base_sources.json` | 增量状态：amane ETag、MDCx digest | `base-db.yml` |
| `data/popularity_stash.json` / `data/popularity_jav.json` | 人气排名文件（uuid → rank），权威；同时投影成库里的 `popularity_rank` 字段 | `update-popularity.yml` |
| `data/avatars_stash/` / `data/avatars_jav/` | 候选头像分片索引（各 128 片，按 id 哈希），页面「换头像」按片加载 | `build-avatar-index.yml` |
| `data/avatar_choices.json` | 人工选图结果（key → 图片 URL），**网页选图写回**，优先级高于自动抓图 | `avatar-pick.yml` |
| `data/actor_dict.local.csv` | 手工补充字典，覆盖主字典同名条目 | 你 |

> 静态站数据全部 AES-256-GCM 加密，仓库与 CDN 上只有 `site/data/**/*.enc` 密文；
> 密码见 GitHub Secret `SITE_PASSWORD`，Cloudflare Worker `SITE_PASSWORD` 须与之相同（验签用）。

单条记录的完整示例见 [`actors.example.json`](actors.example.json)。

### 数据质量体检

`scripts/check_quality.py` 只读地过一遍最终库 `actors_all.jsonl`（也可传任意库），输出覆盖率表和异常清单：
生日/出道年是否合法、三围单位与数值是否自洽、罩杯与标签是否一致、出生地有没有带国家、
简介是否重复或掺日文、同一站点 ID 有没有指向两个人、头像有没有多人同图。

```bash
python3 scripts/check_quality.py actors_all.jsonl         # 体检最终库
python3 scripts/check_quality.py actors.jsonl --json out.json
python3 scripts/check_quality.py actors.jsonl --baseline 上次的.json   # 顺带对比覆盖率变化
```

有硬性问题（生日/三围格式非法、罩杯非法、出生地未带国家、站点 ID 冲突）时退出码为 1。
`actor-sync.yml` 每轮跑完会自动执行一遍，报告写进该次运行的 Summary，并挂成 `quality-report` artifact。

### 数据质量自愈

同步与补值（`--backfill`）的收尾会自动跑两步幂等治理（`internal/actorsync/dedup.go`），修「同一站点 ID 指向多人」：

1. **修主键串号**：`key` 写着 `javstash:A`，`provider_ids.JavStash` 却是 `B`（refresh 用被污染的别名命中了别人）。以 `key` 为准——库里有 `B` 就抹掉借来的值，没有就恢复成 `A`。
2. **合并重复记录**：共享 provider ID、且**生日/身高/出道年/JavStash ID 都不冲突**的才合并成一条（字段取并集、简介取更长的）。实测可安全合并约 53 组。

**绝不合并**生日或身高对不上的记录——那多半是字典把两个真人混并了（如 1990-08-31/152cm 与 1990-11-03/163cm 是两个人）。这类残余冲突（约 434 条）会在体检报告里继续列出，等人工核对字典，不自作主张删数据。实测一轮治理后：站点 ID 冲突 642→434、重名 102→60、重复头像 81→37，无任何检查项恶化。

### 静态站（GitHub Pages）

`scripts/build_site.py` 把 `actors.jsonl` 派生成一个纯静态的搜索页，`pages.yml` 负责生成与发布；
模板在 `site_src/`（`index.html` + `assets/app.js` + `assets/tables.js` + `assets/style.css`），生成物 `site/` 不入库。

```bash
python3 scripts/build_site.py actors.jsonl   # 本地生成，产物在 site/
python3 -m http.server -d site 8000          # 打开 http://localhost:8000
```

页面有三个视图（顶部切换，搜索框共用）：

| 视图 | 数据 | 用途 |
|---|---|---|
| 演员 | `actors.jsonl` | 成品记录：搜索/筛选/排序、点开看三围/生日/出身/别名/简介/外链 |
| 字典 | `actor_dict.csv` | 抓取清单的合并结果（68k 行按人归并成 23k 行） |
| MDCx | `mdcx_profiles.csv` | MDCx 原始档案，点开一行看它的简介原文 |

字典和 MDCx 用来**对照**：名字能对上演员库的会变成链接，点一下直接打开成品详情；
反过来在演员详情底部有「MDCx 档案 / 字典条目」，点进去按日文原名预填搜索。

体积上的取舍：主索引 `site/data/actors.json` 1.6 万条约 3.3MB（gzip 后约 1MB），
字段压成定长数组、头像域名缩写（`~g/` gfriends、`~t/` thepodb、`~j/` javstash、`~s/` stashdb）
由前端展开；简介和主页链接只有约 9% 的人有，拆成 16 个 `data/detail/<i>.json` 分片，
点开详情才拉对应那一片。

## 快速开始（本地）

```bash
# 1. 准备密钥（TPDB / JavStash 至少一个，否则所有演员都会判成 no_source）
cp secrets.env.example secrets.env   # 填好，文件已被 .gitignore 排除

# 2. 生成中文字典（仓库里已有 actor_dict.csv，一般不用重生成）
python3 scripts/build_base_db.py                    # 自动下两个源；都没变会直接跳过
python3 scripts/build_base_db.py --offline ~/mdcx_db   # 用本地已有的 xml/sqlite

# 3. 导出 MDCx 档案（把 sqlite 折成扁平 CSV）
python3 scripts/export_profiles.py --offline ~/mdcx_db -o /tmp/mdcx_profiles.csv

# 4. 先空跑看看会抓谁
MDCX_CSV=/tmp/mdcx_profiles.csv ACTORS_DRY_RUN=1 go run ./cmd/actorsync --limit 3 --verbose

# 5. 真跑
MDCX_CSV=/tmp/mdcx_profiles.csv GFRIENDS=1 THEACTORBASE=1 ACTORS_CONCURRENCY=6 \
  go run ./cmd/actorsync --limit 100

# 6. 全量首铺（约 21k 人，建议本地跑或调大 ACTORS_LIMIT）
MDCX_CSV=/tmp/mdcx_profiles.csv GFRIENDS=1 THEACTORBASE=1 ACTORS_CONCURRENCY=10 \
  go run ./cmd/actorsync
```

## 配置

优先级：**命令行 flag > 环境变量 > `config.local.go` > 默认值**。

### 数据源

| 环境变量 | 必填 | 说明 |
|---|---|---|
| `JAVSTASH_API_KEY` | ✅ | 日系主力源，**生日唯一权威**，也提供主页 ID |
| `TPDB_API_KEY` | 建议 | 三围兜底（MDCx 缺项时才用）+ 体重/长简介 |
| `STASHDB_API_KEY` | 可选 | 欧美演员兜底 |
| `WIKI_EMAIL` | 可选 | 维基 API 的 User-Agent 联系邮箱，填了更礼貌 |
| `TPDB_ENDPOINT` / `JAVSTASH_ENDPOINT` / `STASHDB_ENDPOINT` | 可选 | 换镜像/代理时用 |

### 离线数据源与无 Key 网页源

| 环境变量 | 说明 |
|---|---|
| `MDCX_CSV` | MDCx 档案 CSV（`scripts/export_profiles.py` 产出）。出生地/罩杯/身高/出道年/标签/中文名/罗马字都靠它 |
| `GFRIENDS=1` | 启用 gfriends 头像库（要拉 6MB 索引） |
| `GFRIENDS_INDEX` | 本地 `Filetree.json` 路径，填了就不联网拉；调试用 |
| `THEACTORBASE=1` | 启用 theactorbase 中文简介兜底（抓网页，比 API 慢） |

以下五个**默认开启**，不需要 Key；设成 `0` 可单独关掉以加快调试：

| 环境变量 = `0` | 关掉什么 | 对结果的影响 |
|---|---|---|
| `DRAMAFACE=0` | 猜 slug 抓 dramaface 简介 | 少一批长中文简介 |
| `YINRENLU=0` | 映人录：搜索 → 详情页 | 少中文简介、生日/出道年兜底 |
| `CINEWHO=0` | 影中人：搜索 → JSON-LD | 少中文简介、生日/身高/三围兜底 |
| `IDOLDB=0` | MagicBude/jav-idol-db 的 114 份 `profile.json` | 少少量中文简介和结构字段 |
| `CASTWIKI=0` | 卡司Wiki：搜索 → JSON-LD | 少一批长中文简介（600–1000 字，只对知名演员有效） |

三个中文人物站都先按**原名精确对账**才采信；串人的概率远低于按名字索引的 MDCx。

### 文件与行为

| 环境变量 | 默认 | 说明 |
|---|---|---|
| `ACTOR_DICT` | `actor_dict.csv` | 中文字典 |
| `ACTOR_DICT_LOCAL` | `data/actor_dict.local.csv` | 手工补充字典 |
| `ACTORS_FILE` | `actors.jsonl` | 日系源库路径（最终库见 `actors_all.jsonl`）；写成 `.json` 时内容仍是 JSONL |
| `ACTORS_MANIFEST` | `actors.manifest.json` | 健康度快照 |
| `ACTORS_XLSX` | `actors.xlsx` | 导出表格 |
| `ACTORS_TXT` | `actors.txt` | 手工追加清单（可空、可不存在） |
| `ACTORS_LIMIT` | `0` | 本轮最多处理多少个，0 = 不限 |
| `ACTORS_CONCURRENCY` | `1` | 并发抓取数，首铺调到 10；**没有对应 flag，只能走环境变量** |
| `ACTORS_DRY_RUN` | — | `1` = 只打印不写盘 |
| `ACTORS_VERBOSE` | — | `1` = 打印每个源的命中情况 |

### Secrets 一次性配置

Actions 里没有 `config.local.go`，只能走 Secrets。逐个在网页点太啰嗦，用脚本：

```bash
cp secrets.env.example secrets.env   # 填好值，文件已被 .gitignore 排除
gh auth login                        # 只需一次
./scripts/setup-secrets.sh           # 批量写入，空值会跳过
gh secret list                       # 核对
```

## 命令行

```bash
actorsync [flags]

  --names actors.txt   手工补充清单（字典之外再加人）
  --limit N            本轮最多处理多少个（0 = 不限）
  --dry-run            只打印，不写本地文件
  --refresh 名字,名字   重抓指定演员（不在字典里的人也行，会当新人抓）
  --refresh-all        重抓库里所有演员（配合 --limit 0 才是真全量）
  --fill-missing       只重抓有缺字段的已有演员，只填空位、不覆盖已有值
  --fill-fields 字段   配合 --fill-missing，逗号分隔；留空=全部可补字段
  --fill-order 顺序    挑人顺序：complete=最完整优先（默认，产出最高）/ missing=缺得最多优先 / name
  --fill-min-age N     补过的记退避 N 天，N 天内不再重抓，让队列往后走（0=不跳过）
  --xlsx actors.xlsx   导出 Excel 的路径
  --no-xlsx            不导出 Excel
  --verbose            打印每个源的命中情况
  --data / --manifest  自定义文件路径


```

### 清单从哪来

**字典里的全部演员**（`actor_dict.csv` 的「日文名」列，约 21,322 人）+ `actors.txt` 里手工追加的名字。
`actors.txt` 可以不存在或为空，不报错。

每轮只处理「还没入库」和「到了重试时间」的人，已 `ok` 的不会重抓。

## 数据结构

`schema_version` 为 3。空值是 `null` 不是空字符串，数组空时是 `[]`。

| 字段 | 类型 | 说明 |
|---|---|---|
| `key` | string | 主键。`javstash:` → `stashdb:` → `tpdb:` → `name:<sha1>` 降级，写入后不再变 |
| `name` | string | **中文名**，Emby 的 `Name` |
| `name_original` | string? | 日文原名 |
| `aliases` | string[] | 别名（来自 MDCx） |
| `gender` | string? | `female` / `male`，小写 |
| `birth_date` | string? | `1996-05-10`，JavStash 优先、MDCx 兜底（40.9% → 65.7%），再退中文人物站 |
| `birth_date_source` | string? | `javstash` / `mdcx` / `yinrenlu` / `cinewho` / `idoldb` / `castwiki` |
| `birth_place` | string? | 中文地名，都道府县级带国家：`日本·东京都`；只有国家时写 `日本` |
| `country` | string? | 两位码，从出生地反推，如 `JP` |
| `height_cm` | int? | 身高厘米 |
| `weight_kg` | int? | 体重公斤。**只有 JavStash / TPDB 有**，MDCx 无此字段 |
| `measurements` | string? | **英寸**，首段是「底围+罩杯」：`36J-25-39`。没有罩杯数据时首段退回胸围：`44-25-39` |
| `measurements_unit` | string? | 恒为 `in`；空表示没有三围 |
| `cup_size` | string? | 纯字母，如 `E`；来自 MDCx（73.1%），同时拼进 `measurements` 首段 |
| `career_start` | int? | 出道年份，取 MDCx `career_period` 的首年 |
| `tags` | string[] | 标签，来自 MDCx（覆盖 43.3%，已过滤敏感/未成年相关） |
| `bio` | string? | 简介，只要中文；维基 → dramaface → theactorbase → 映人录 → 影中人 → jav-idol-db → 卡司Wiki，谁长用谁 |
| `bio_lang` | string? | `zh` / `ja` / `en` |
| `avatar` | string? | 头像**网络地址**（数据源原图），不下载转存 |
| `avatar_cn` | string? | 国内可访问镜像（jsDelivr），只有 gfriends 的图有 |
| `avatar_source_site` | string? | `gfriends` / `javstash` / `tpdb` / `theactorbase` |
| `homepage_url` | string? | Emby 的 `HomePageUrl`，JavStash → TPDB 降级 |
| `provider_ids` | object | `{JavStash, StashDB, TPDB, ...}` |
| `status` | string | `ok` / `partial` / `skipped` / `no_source` / `failed` |
| `sources` | object | 各源是否命中：`mdcx` `wiki` `javstash` `stashdb` `tpdb` `theactorbase` `gfriends` |
| `fail_count` | int | 连续失败次数 |
| `retry_after` | string? | 下次可重试时间 |
| `created_at` `scraped_at` | string | UTC ISO8601 |

### 状态机

| status | 含义 | 后续行为 | 进 `actors.json` |
|---|---|---|---|
| `ok` | 至少关键字段有值 | 不再抓 | ✅ |
| `partial` | 命中了源，但生日和简介都没有 | 不再抓（除非 `--refresh`） | ✅ |
| `skipped` | 性别为男，不是目标演员（实测 9.5%） | 不重抓 | ❌ |
| `no_source` | 所有源都查无此人（多是片商/导演/系列名混进字典） | 180 天后再试 | ❌ |
| `failed` | 网络/限流错误 | 2、4 天后重试；连续 3 次转 `no_source` | ❌ |

`actors.jsonl` 保留全部五种状态（让 `plan.go` 认出「已经试过了」，不必重抓），
`actors.json` 只导出 `ok` / `partial`。所以 **2 万行的 jsonl 不等于 2 万个演员**，
看可用人数要看 `actors.manifest.json` 的 `by_status`。

### 并发模型

抓取（网络 IO，可并发）和落库（写文件，必须串行）是分开的两段：
`FetchPhase` 只返回 `FetchResult`、不碰 DB，`ApplyPhase` 单协程按序写入。
所以 `ACTORS_CONCURRENCY=10` 不会写坏文件。

## 中文字典（很重要）

`actor_dict.csv` 是**别名 → 中文名 + 日文名**的映射，4 列：

```csv
别名,日文名,中文名,来源
小凑よつ叶,小湊よつ葉,小凑四叶,mdcx
こみなとよつば,小湊よつ葉,小凑四叶,amane
```

- 同一个日文名会有多行（每个别名一行），加载时合并
- 约 68,343 个别名 / 21,312 个演员 / 21,301 个有中文名
- **不要手改这个文件**，它是 `base-db.yml` 的产物，每次都会被覆盖

上游不仅收女优，还收导演、片商、作品系列名。这些条目在同步阶段会挨个去
JavStash / TPDB / 维基查、然后全部落空变成 `no_source`，白烧一轮请求，所以
`build_base_db.py` 的 `clean_actor_name()` 在生成清单时就把它们剔掉：

| 判据 | 例子 |
|---|---|
| 导演头衔 | `AV監督トッキー` |
| 性别符号 | `ようく♂` |
| 素人标签 | `素人(万引き娘)`、`素人（円光娘）` |
| 片商 / 系列名（整名精确匹配） | `SOD`、`WILD SEVEN`、`TECH`、`S級素人` |
| 下划线 → 规范成空格（**不丢**） | `Kristina_Rose` → `Kristina Rose` |

下划线那条是「修正」不是「删除」：拉丁名里的空格被上游写成 `_`，改回空格还能
继续搜到；片商名只做整名匹配，`TECHNO`、`SODA みく` 这类真名不会被误杀。规则改了
要同步 `scripts/test_build_base_db.py`。

旧字典留下的下划线记录（`Kristina_Rose` / `Lucy_Heart`）仍留在 `actors.jsonl` 备查，
但 `Exportable()` 会把它们挡在 `actors.json` 之外——否则新名字和旧名字会在 Emby 里
重复成两条。

手工补充写 `data/actor_dict.local.csv`（两列就够，`中文名,日文名`），它覆盖主字典同名条目：

```csv
中文名,日文名
小凑四叶,小湊よつ葉
```

生成脚本也能单独跑：

```bash
python3 scripts/build_base_db.py                  # 自动下载；--force 忽略缓存；--dry-run 只统计
python3 scripts/export_profiles.py -o /tmp/mdcx_profiles.csv
```

> 简繁归一的对照表是 amane 的 `zh2Hant`（10,242 条，由 `export_profiles.py` 联网拉取，
> 或用 `--zhcdict 本地文件.json` 指定）。它**不含日文新字体**（県→县、顔→颜、豊→丰），
> 所以脚本里另有一张 `JP_VARIANT` 映射表补齐，否则会出现「爱知県」这种半日半中的出生地。
> 表拉不到时只打一行日志、跳过归一化，不会让流水线挂掉。

## 头像

取图顺序：**gfriends → 数据源原图**（JavStash / TPDB / theactorbase，取 `images[0]`）。

gfriends 覆盖 66.5%（14,188 / 21,322），目录之间有优先级：

| 优先级 | 目录 | 实测 |
|---|---|---|
| 1 | `0-Hand-Storage` | 精选库，1235×1851，但只覆盖 89 人 |
| 2 | `y-Minnano` | 覆盖 58%，1049×1372 |
| 3 | `z-DMM(骑)` / `z-DMM(步)` / `y-AVDC` / `z-Derekhsu` | 覆盖率 11~29% |
| 末 | `9-Javrave` / `8-Warashi` | 250×300 缩略图，只在没有别的目录时才用 |

**有两个坑，都写在代码注释里了：**

1. `Filetree.json` 顶层是 `{Content, Information}`，`Information` 里是数字
   （`TotalNum`/`TotalSize`/`Timestamp`），不能整体当三层 map 解析。
2. `Content/<目录>` 下 **key 和 value 的配对是坏的**——实测 36.8% 对不上，
   例如 key 是 `桃乃木かな.jpg` 而 value 指向 `AI-Fix-松嶋真麻.jpg`（已下载肉眼确认：
   文件名叫什么就是谁，错的是配对）。但同一目录里 key 集合和 value 集合**完全相同**，
   所以「这个目录里有哪些文件」可信，「哪个文件对应哪个名字」不可信。
   实现上只用 value 建「实际存在的文件名」集合，完全不拿 key 做映射，
   既不张冠李戴，也不会拼出 404。

`AI-Fix-*` 是 AI 修图过的版本，同一个人同时有两版时优先原图；只有 AI-Fix 版时才用。

> 注意：数据源原图是 CDN 链接，部分带防盗链/签名，过一段时间可能 403。
> 若头像失效，可在静态站点开演员，用名字旁的相机按钮换一张。


## 人工选图（静态站）

点开演员详情 → 名字旁相机按钮 → 选一张候选图 → 提交。后台自动写回数据库并重建页面。

## GitHub Actions

仓库 Settings → Secrets and variables → Actions 里把上表的变量逐个加进去，然后按顺序：

1. 手动跑一次 `base-db`，确认 `actor_dict.csv` 有 3MB 左右、2 万多演员
2. 手动跑一次 `actor-sync`（`limit=10` 先验证链路）
3. 没问题再放开 `limit=0` 首铺

- 定时：每天 04:00 UTC
- 手动：可指定 `limit`、`concurrency`、`dry_run`、`refresh`、`refresh_all`、`fill_missing`、`fill_fields`、`fill_order`、`fill_min_age`、`backfill`
  - 全量重抓：`refresh_all=true` + `limit=0`（四种改写模式互斥，不能同时勾）
  - 只补缺字段：`fill_missing=true`，默认补全部可补字段；只想补简介和生日就填 `fill_fields=bio,birthday`
  - 挑人顺序：`fill_order` 默认 `complete`（资料最全的先补，产出最高）。实测补简介：`missing` 2000 人补到 3.35%，`complete` 补到 4.35%；连生日和出道年都没有的人，拿到简介的概率是 0
  - 不重复抓：`fill_min_age=21` 让这轮补过的人在 21 天内不再被抓（标记写在 `retry_after`）。判据不用 `scraped_at`：它会被 `refresh_all` 顺手刷新，刷新完所有人都算「刚抓过」，过滤会把整张计划清空——这个坑已经踩过
  - 补离线字段：`backfill=true`（不联网），顺带把存量出生地补成 `日本·东京都`
  - 补缺字段只认 `ok/partial` 记录，重抓后逐字段填空，已有值/status/头像都保留
- 有变化才 commit，无变化不产生空提交
- 同一时间只跑一轮（`concurrency: actor-data`）
- `actor-sync` 超时 350 分钟

## 注意

- **默认不刷新老记录**。演员补了新简介不会自动更新；用 `--refresh 名字` 单抓、
  `--refresh-all --limit 0` 全量覆盖重抓，或 `--fill-missing` 只挑缺字段的记录补值。
- **不在 MDCx 里的人也能抓**。MDCx 只是字段地基，不是准入闸门：它查不到就只记一条 miss，
  继续走维基 → JavStash → StashDB/TPDB → 中文站。`--refresh 名字` 里的名字如果字典和
  `actors.txt` 都没有，会临时补进本轮清单（库里有记录就刷新，没有就当新人抓）；
  代价是没有 MDCx 那份三围/罩杯/出生地/标签打底，只能靠在线源兜。
- **不加锁**。如果两条记录用同一个名字，头像会互相覆盖（后写的胜）。
- `key` 一旦写入就不再改，即使后来匹配到了 JavStash ID——避免同一人出现两条。
- **三围会换算**。MDCx 的厘米分项换算成英寸，并用日标杯差反推底围，写成 `36J-25-39`
  这种欧美标法（误差约一码，见 `docs/actor-fields.md`）。TPDB 的原文本来就是这个写法，直接留用。
- **`docs/actor-fields.md` 与代码里的 `schema_version` 必须同步**，改字段先改文档。
