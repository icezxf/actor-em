package actorsync

import (
	"encoding/csv"
	"io"
	"os"
	"sort"
	"strings"
)

// Dict 是「别名 → 日文名」映射表，外加「日文名 → 中文名」反查。
//
// 清单里的演员名多为中文，而 JavStash / TPDB 只认日文或罗马字，
// 没有这层映射，日系演员基本搜不到。
//
// 文件由 scripts/build_base_db.py（工作流 1）生成，四列：
//
//	别名,日文名,中文名,来源
//
// 也兼容旧的两列格式（中文名,日文名）。
type Dict struct {
	m            map[string]string   // 别名（规范化）→ 日文名
	zh           map[string]string   // 日文名（规范化）→ 首选中文名（Emby 的 Name）
	aliasesByJP  map[string][]string // 日文名（规范化）→ 该人的全部别名（含所有中文名）
}

// dictKey 是字典内部的键：NormalizeName 之后再统一繁简字形。
//
// 只用在这里，不改 NormalizeName 本身——那样会波及 BuildKey（名字哈希主键）
// 和日文源匹配，风险太大。字典是自建索引，内部用哪种字形都自洽。
func dictKey(s string) string {
	s = NormalizeName(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if s2, ok := tradToSimp[r]; ok {
			b.WriteRune(s2)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func NewDict() *Dict {
	return &Dict{
		m:           map[string]string{},
		zh:          map[string]string{},
		aliasesByJP: map[string][]string{},
	}
}

// LoadDict 读 CSV。文件不存在时返回空字典，不报错。
func LoadDict(path string) (*Dict, error) {
	d := NewDict()
	if path == "" {
		return d, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return d, nil
		}
		return d, err
	}
	defer f.Close()

	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true
	first := true

	// 两遍扫描：先算出「这个别名到底属于几个人」。
	// 字典来自 amane + MDCx 两个源，同一条目经常冲突，例如：
	//   鎌田里香 → 桃乃木香奈（mdcx）
	//   鎌田里香 → 菊池まや  （mdcx）
	//   Momo-chan → 四乃宮もも / Momo-Chan → 桃乃木香奈
	// 若照单全收，这些共享别名会把不同演员串成一张连通图，
	// 一个人能拿到几十上百个别人的别名（线上曾有 241 个的）。
	// 所以：只有「唯一归属」的别名才进 aliasesByJP。
	type dictRow struct{ alias, jp, zh string }
	var rows []dictRow
	aliasOwners := map[string]map[string]bool{} // 别名(规范化) → 日文名集合

	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue
		}
		if len(rec) < 2 {
			continue
		}
		alias := strings.TrimSpace(rec[0])
		jp := strings.TrimSpace(rec[1])
		zh := ""
		if len(rec) >= 3 {
			zh = strings.TrimSpace(rec[2])
		}
		if first {
			first = false
			if isDictHeader(alias) {
				continue // 跳过表头
			}
		}
		if alias == "" || jp == "" {
			continue
		}
		rows = append(rows, dictRow{alias: alias, jp: jp, zh: zh})
		jpKey := dictKey(jp)
		for _, k := range []string{dictKey(alias)} {
			if k == "" {
				continue
			}
			if aliasOwners[k] == nil {
				aliasOwners[k] = map[string]bool{}
			}
			aliasOwners[k][jpKey] = true
		}
		if zh != "" {
			zhKey := dictKey(zh)
			if aliasOwners[zhKey] == nil {
				aliasOwners[zhKey] = map[string]bool{}
			}
			aliasOwners[zhKey][jpKey] = true
		}
	}

	// 先把「同一个人」的多种日文名写法并起来：
	//   36959 桃乃木かな  → jp=桃乃木かな
	//   36960 桃乃木香奈  → jp=桃乃木かな
	//   36961 Kana Momonogi → jp=桃乃木香奈
	// 桃乃木かな 和 桃乃木香奈 归一化后不相等，不并起来就会算成两个人，
	// 别名归属统计跟着失真。规则：某行的别名恰好是另一行的日文名 → 同一人。
	parent := map[string]string{}
	var find func(string) string
	find = func(x string) string {
		p, ok := parent[x]
		if !ok || p == x {
			return x
		}
		r := find(p)
		parent[x] = r
		return r
	}
	// 合并时限制组的规模：字典是 amane/MDCx 的映射表，本身就存在链式结构
	// （A 是 B 的别名、B 是 C 的别名…），无脑并查集会把几十个不相干的人
	// 串成一"人"，别名数直接爆到上百。超过上限就不合，宁可少认几个别名。
	const maxGroup = 12
	size := map[string]int{}
	union := func(a, b string) {
		ra, rb := find(a), find(b)
		if ra == rb {
			return
		}
		sa, sb := size[ra], size[rb]
		if sa == 0 {
			sa = 1
		}
		if sb == 0 {
			sb = 1
		}
		if sa+sb > maxGroup {
			return
		}
		parent[rb] = ra
		size[ra] = sa + sb
	}
	jpSet := map[string]bool{}
	for _, row := range rows {
		jpKey := dictKey(row.jp)
		aliasKey := dictKey(row.alias)
		if parent[jpKey] == "" {
			parent[jpKey] = jpKey
		}
		if jpSet[aliasKey] {
			union(jpKey, aliasKey) // 别名也是某人的日文名 → 同一人
		}
		jpSet[jpKey] = true
	}
	// 按等价类重算归属
	owners := map[string]map[string]bool{}
	for _, row := range rows {
		root := find(dictKey(row.jp))
		for _, k := range []string{dictKey(row.alias), dictKey(row.zh)} {
			if k == "" {
				continue
			}
			if owners[k] == nil {
				owners[k] = map[string]bool{}
			}
			owners[k][root] = true
		}
	}

	// 第二遍：写入映射；别名只在「唯一归属」时才当作某人的别名。
	for _, row := range rows {
		jpKey := find(dictKey(row.jp)) // 同一人的多种写法落到同一个桶
		d.m[dictKey(row.alias)] = row.jp
		if row.zh != "" {
			if _, ok := d.zh[jpKey]; !ok {
				d.zh[jpKey] = row.zh
			}
			zhKey := dictKey(row.zh)
			if _, ok := d.m[zhKey]; !ok {
				d.m[zhKey] = row.jp
			}
		}
		// 同一个日文名可能有多行（不同来源给出不同中文名/别名），都算别名。
		// 但一个别名若同时指向多个日文名，就不能算任何一个人的——分不清。
		if len(owners[dictKey(row.alias)]) == 1 {
			d.aliasesByJP[jpKey] = appendUnique(d.aliasesByJP[jpKey], row.alias)
		}
		if row.zh != "" && len(owners[dictKey(row.zh)]) == 1 {
			d.aliasesByJP[jpKey] = appendUnique(d.aliasesByJP[jpKey], row.zh)
		}
	}
	return d, nil
}

func appendUnique(list []string, s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return list
	}
	n := dictKey(s)
	for _, v := range list {
		if dictKey(v) == n {
			return list
		}
	}
	return append(list, s)
}

func isDictHeader(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "别名", "中文名", "zh_name", "alias", "name":
		return true
	}
	return strings.Contains(s, "中文") || strings.Contains(s, "别名")
}

// Lookup 按别名查日文名，查不到返回空串。
func (d *Dict) Lookup(name string) string {
	if d == nil {
		return ""
	}
	return d.m[dictKey(name)]
}

// ChineseName 按日文名反查中文名，查不到返回空串。
func (d *Dict) ChineseName(jp string) string {
	if d == nil {
		return ""
	}
	return d.zh[dictKey(jp)]
}

// AllAliases 返回字典里某个日文名对应的全部别名（含所有中文名）。
// 传入的 name 可以是日文名本身，也可以是任一别名/中文名——先解析回日文名再取。
// 返回的切片是副本，调用方可安全修改。
func (d *Dict) AllAliases(name string) []string {
	if d == nil {
		return nil
	}
	jp := d.m[dictKey(name)]
	if jp == "" {
		jp = name
	}
	src := d.aliasesByJP[dictKey(jp)]
	out := make([]string, len(src))
	copy(out, src)
	return out
}

// Merge 用另一份字典覆盖当前字典，用于手工补充条目。
// 主字典会被工作流 1 覆盖，手工维护请写在补充字典里。
func (d *Dict) Merge(other *Dict) {
	if d == nil || other == nil {
		return
	}
	for k, v := range other.m {
		if v != "" {
			d.m[k] = v
		}
	}
	for k, v := range other.zh {
		if v != "" {
			d.zh[k] = v
		}
	}
	for k, list := range other.aliasesByJP {
		for _, s := range list {
			d.aliasesByJP[k] = appendUnique(d.aliasesByJP[k], s)
		}
	}
}

// Size 用于启动日志。
func (d *Dict) Size() int {
	if d == nil {
		return 0
	}
	return len(d.m)
}

// Actors 返回字典里所有唯一的日文名，按名字排序。
// 工作流 2 用它作为待抓清单——字典就是演员总表。
func (d *Dict) Actors() []string {
	if d == nil {
		return nil
	}
	seen := make(map[string]bool, len(d.m))
	out := make([]string, 0, len(d.m))
	for _, jp := range d.m {
		if jp != "" && !seen[jp] {
			seen[jp] = true
			out = append(out, jp)
		}
	}
	sort.Strings(out)
	return out
}
