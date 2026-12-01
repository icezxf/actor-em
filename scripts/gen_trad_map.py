#!/usr/bin/env python3
"""从 actor_dict.csv 提取繁→简字形映射，生成 internal/actorsync/tradmap.go。

字典里同一个人常被写成繁简两种字形（鎌田里香 / 镰田里香），
NormalizeName 不统一字形时，这两条互不相干，于是：
  - 「这个别名属于谁」判不出来，冲突检测失效；
  - 别名顺着共享别名跨人传播，一条记录能攒上百个别人的名字。

只收字典里实际出现过的字对，表小且够用。改字典后重跑本脚本：
  python3 scripts/gen_trad_map.py
"""
import csv
import os
import sys

try:
    from zhconv import convert
except ImportError:
    sys.exit("需要 zhconv：pip install zhconv")

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SRC = os.path.join(ROOT, "actor_dict.csv")
OUT = os.path.join(ROOT, "internal", "actorsync", "tradmap.go")

pairs = {}
with open(SRC, encoding="utf-8-sig") as f:
    for rec in csv.reader(f):
        for field in rec[:3]:
            if not field:
                continue
            simp = convert(field, "zh-cn")
            if simp == field or len(simp) != len(field):
                continue
            for a, b in zip(field, simp):
                if a != b and ord(a) > 127 and ord(b) > 127:
                    pairs[a] = b

items = sorted(pairs.items(), key=lambda kv: -ord(kv[0]))
lines = []
for i in range(0, len(items), 8):
    lines.append("\t" + " ".join(f"'{a}': '{b}'," for a, b in items[i:i + 8]))

go = '''package actorsync

// 繁→简 字形映射：只收 actor_dict.csv 里实际出现过的字对，
// 由 scripts/gen_trad_map.py 生成（字典 + zhconv），别手改。
//
// 为什么需要：字典里同一个人会被写成繁简两种字形，例如
//   行36969 鎌田里香 → 桃乃木香奈
//   行57830 镰田里香 → 菊池まや
// 归一化不做字形统一时这两条互不相干，冲突检测失效，
// 别名就会顺着共享别名把不同演员串成一张连通图（线上曾有 241 个别名的记录）。
var tradToSimp = map[rune]rune{
%s
}
''' % "\n".join(lines)

with open(OUT, "w", encoding="utf-8") as f:
    f.write(go)
print(f"字对 {len(items)} 个 → {OUT}")
