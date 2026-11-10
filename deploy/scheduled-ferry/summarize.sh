#!/bin/sh
# summarize.sh — 汇总 nodeferry 定时摆渡测试的日志，出一份可直接评审的统计
#
# 数据源（按可信度排序）：
#   1) logs/<A|B>-<日期>.jsonl  报告流，**唯一主源**（契约冻结、逐台精度、覆盖最全）
#   2) logs/legacy/*.json       历史按次报告（与报告流重叠，按 方向+startedAt 去重）
#   3) logs/tally.tsv           台账，用于交叉校验、并补齐"没有报告的运行"
#   4) logs/<A|B>-<日期>.log    人读日志，**仅 --explain 时读取**，不参与任何数字
#
# 口径：
#   运行成功率 = ok/(ok+failed)，跳过不进分母；真搬成功率只算 path=source
#   危险失败   = migrationDone=true 且 outcome=failed（唯一的止损线）
#
# 只读：不写日志目录、不调集群、不依赖网络。临时文件写在 mktemp 目录里。
# 依赖：POSIX sh、jq、awk、sort。
#
# 判据（对应 docs/scheduled-ferry-test.md §7）：
#   运行成功率 ≥ 99% ｜ 危险失败 = 0 ｜ 跳过率 < 5% ｜ 耗时退化 ≤ 20% ｜ 数据新鲜度 ≤ 30 分钟
set -u
LC_ALL=C
export LC_ALL

PROG=${0##*/}
VERSION="1.0"

DIR=/root/.nodeferry/logs
DAYS=7
SINCE=""
UNTIL=""
DIRFILTER=""
NODE=""
EXCLUDE_VERIFY=0
LIST=0
EXPLAIN=""
KNOWN_GAPS=""

TH_SUCCESS=99.0
TH_SKIP=5.0
TH_DEGRADE=20.0
TH_FRESH_MIN=30
ALIGN_SEC=120
TOL_SEC=2      # 台账与报告配对容差（秒）：台账 TS 在启动 nodeferry 之前取，跨秒会差 1 秒

usage() {
	cat <<EOF
$PROG $VERSION — nodeferry 定时摆渡日志汇总

用法: $PROG [选项]

  --dir <目录>       日志目录（默认 $DIR；也可指向拷下来的一份副本）
  --days N           统计最近 N 天（默认 $DAYS）
  --since <日期>     起始日期 YYYY-MM-DD
  --until <日期>     结束日期 YYYY-MM-DD（默认今天）
  --dir-filter A|B   只看某个方向
  --node <IP>        只看某台节点（只影响台次级统计）
  --exclude-verify   只统计真搬（path=source）
  --list             附逐次运行明细表
  --explain <时刻>   打印该次运行的人读日志片段（如 2026-11-06T15:45）
  --known-gaps <文件> 已解释缺口的登记文件（默认 <日志目录>/known-gaps.txt）
  -h, --help         显示本帮助

退出码: 0 正常 ｜ 2 用法错误或窗口内没有运行记录
EOF
}

die() { printf '%s: %s\n' "$PROG" "$1" >&2; exit 2; }

# ── 参数 ────────────────────────────────────────────────────────────────
while [ $# -gt 0 ]; do
	case "$1" in
		--dir)            [ $# -ge 2 ] || die "--dir 缺少参数"; DIR=$2; shift 2 ;;
		--days)           [ $# -ge 2 ] || die "--days 缺少参数"; DAYS=$2; shift 2 ;;
		--since)          [ $# -ge 2 ] || die "--since 缺少参数"; SINCE=$2; shift 2 ;;
		--until)          [ $# -ge 2 ] || die "--until 缺少参数"; UNTIL=$2; shift 2 ;;
		--dir-filter)     [ $# -ge 2 ] || die "--dir-filter 缺少参数"; DIRFILTER=$2; shift 2 ;;
		--node)           [ $# -ge 2 ] || die "--node 缺少参数"; NODE=$2; shift 2 ;;
		--exclude-verify) EXCLUDE_VERIFY=1; shift ;;
		--list)           LIST=1; shift ;;
		--explain)        [ $# -ge 2 ] || die "--explain 缺少参数"; EXPLAIN=$2; shift 2 ;;
		--known-gaps)     [ $# -ge 2 ] || die "--known-gaps 缺少参数"; KNOWN_GAPS=$2; shift 2 ;;
		-h|--help)        usage; exit 0 ;;
		*)                usage >&2; die "未知参数: $1" ;;
	esac
done

case "$DIRFILTER" in ""|A|B) ;; *) die "--dir-filter 只能是 A 或 B" ;; esac
# --days 只接受 ^[1-9][0-9]*$：`0` 会让 date -v-0d 失败、`08` 会被 sh 当成八进制报错，
# 两者此前都落进"无法计算日期窗口，改为扫描全部文件"，把窗口静默扩到 0000-01-01 且退出码仍为 0。
case "$DAYS" in
	[1-9]|[1-9][0-9]*) ;;
	*) die "--days 必须是正整数（不接受 0 与前导零）: $DAYS" ;;
esac

[ -d "$DIR" ] || die "目录不存在: $DIR"
command -v jq >/dev/null 2>&1 || die "需要 jq"

# ── 时间窗口与时间域 ────────────────────────────────────────────────────
# 脚本里有两套时间域，必须分清（执行机时区由 UTC 改成 Asia/Shanghai 时混过一次）：
#   * 墙钟域：运行当时**那台机器**的本地墙钟。报告 startedAt 去掉时区偏移后就是它
#     （Go 的 time.Now() 带本机偏移：UTC 时期写 "Z"，现在是 "+08:00"），台账第 1 列同理。
#     "哪一天"这类日历问题一律在这个域里做——窗口筛选（--since/--until/--days）、
#     缺口时隙、台账↔报告配对。它与文件名日期同源，所以跨时区切换前后的历史数据
#     也不会被整体平移（这是与"一律换算成真 epoch"的关键区别，已用真实产物实测）。
#   * 真 epoch 域：只用于和"现在"比（数据新鲜度）。报告 startedAt 自带偏移，减掉它才是真 epoch；
#     没有偏移的墙钟（台账第 1 列、万一缺偏移的 startedAt）用本机偏移 OFF 兜底。
# OFF = 本机相对 UTC 的秒数（东八区 = 28800）。解析不出来就按 0 并告警，不静默。
TZOFF_RAW=$(date +%z 2>/dev/null || :)
OFF=$(awk -v z="$TZOFF_RAW" 'BEGIN{
	if (z == "" || z == "Z" || z == "z" || z ~ /^[Uu][Tt][Cc]$/) { print 0; exit }
	if (z !~ /^[+-][0-9][0-9](:?[0-9][0-9])?$/) { print "?"; exit }
	s = (substr(z, 1, 1) == "-") ? -1 : 1
	h = substr(z, 2, 2) + 0
	m = (length(z) >= 5) ? substr(z, length(z) - 1, 2) + 0 : 0
	print s * (h * 3600 + m * 60)
}')
case "$OFF" in
	'') OFF=0 ;;
	'?') printf '%s: 警告：无法解析本机时区偏移（date +%%z = "%s"），按 UTC（+0000）处理；新鲜度与不带偏移的时间可能整体偏移\n' "$PROG" "$TZOFF_RAW" >&2
	     OFF=0 ;;
esac

TODAY=$(date +%Y-%m-%d)
if [ -z "$SINCE" ]; then
	if t=$(date -d "$((DAYS - 1)) days ago" +%Y-%m-%d 2>/dev/null); then
		SINCE=$t
	elif t=$(date -v-"$((DAYS - 1))"d +%Y-%m-%d 2>/dev/null); then
		SINCE=$t
	else
		SINCE=""
		printf '%s: 警告：无法计算日期窗口，改为扫描全部文件\n' "$PROG" >&2
	fi
fi
[ -n "$UNTIL" ] || UNTIL=$TODAY
[ -n "$SINCE" ] || SINCE="0000-01-01"

# ── 临时目录 ────────────────────────────────────────────────────────────
TMP=$(mktemp -d) || die "无法创建临时目录"
trap 'rm -rf "$TMP"' EXIT INT TERM

# awk 公共库：公历 ↔ epoch（纯算术，无外部依赖）
cat >"$TMP/lib.awk" <<'AWKLIB'
function days_from_civil(y, m, d,   era, yoe, doy, doe) {
	y = y - (m <= 2)
	era = int((y >= 0 ? y : y - 399) / 400)
	yoe = y - era * 400
	doy = int((153 * (m + (m > 2 ? -3 : 9)) + 2) / 5) + d - 1
	doe = yoe * 365 + int(yoe / 4) - int(yoe / 100) + doy
	return era * 146097 + doe - 719468
}
function ep_of(y, m, d, H, M, S) { return days_from_civil(y, m, d) * 86400 + H * 3600 + M * 60 + S }
function iso2ep(s,   y, m, d, H, M, S) {
	if (length(s) < 19) return -1
	y = substr(s,1,4)+0; m = substr(s,6,2)+0; d = substr(s,9,2)+0
	H = substr(s,12,2)+0; M = substr(s,15,2)+0; S = substr(s,18,2)+0
	return ep_of(y, m, d, H, M, S)
}
# RFC3339 字符串自带时区相对 UTC 的秒数；旁边的全局 offbad=1 表示"没有可用的时区"。
function tzoff_of(s,   rest, i, p, c, o, body, sign, hh, mm) {
	offbad = 0
	rest = substr(s, 20)                 # 19 个字符之后：小数秒 +（Z 或 ±HH:MM）
	p = 0
	for (i = length(rest); i >= 1; i--) {
		c = substr(rest, i, 1)
		if (c == "+" || c == "-") { p = i; break }
	}
	if (p > 0) {
		o = substr(rest, p); body = substr(o, 2)
		if (body ~ /^[0-9][0-9](:?[0-9][0-9])?$/) {
			sign = (substr(o, 1, 1) == "-") ? -1 : 1
			hh = substr(body, 1, 2) + 0
			mm = (length(body) >= 4) ? substr(body, length(body) - 1, 2) + 0 : 0
			return sign * (hh * 3600 + mm * 60)
		}
	}
	if (rest ~ /^(\.[0-9]+)?[Zz]$/) return 0
	offbad = 1
	return 0
}
# 真 epoch；没有可用时区时用本机偏移 locoff 把墙钟兜底（调用方看 offbad 决定是否告警）。
function true_ep(s, locoff,   w, off) {
	if (length(s) < 19) { offbad = 0; return -1 }
	w = iso2ep(s)
	if (w < 0) { offbad = 0; return -1 }
	off = tzoff_of(s)
	if (offbad) return w - locoff
	return w - off
}
function date2ep(s,   y, m, d) {
	if (length(s) < 10) return -1
	y = substr(s,1,4)+0; m = substr(s,6,2)+0; d = substr(s,9,2)+0
	return ep_of(y, m, d, 0, 0, 0)
}
function civil_from_days(z,   era, doe, yoe, y, doy, mp, d, m) {
	z += 719468
	era = int((z >= 0 ? z : z - 146096) / 146097)
	doe = z - era * 146097
	yoe = int((doe - int(doe/1460) + int(doe/36524) - int(doe/146096)) / 365)
	y = yoe + era * 400
	doy = doe - (365*yoe + int(yoe/4) - int(yoe/100))
	mp = int((5*doy + 2) / 153)
	d = doy - int((153*mp + 2)/5) + 1
	m = mp + (mp < 10 ? 3 : -9)
	y = y + (m <= 2)
	return sprintf("%04d-%02d-%02d", y, m, d)
}
function iso_of(e,   d, h, mi, s) {
	d = int(e / 86400); h = int((e % 86400) / 3600); mi = int((e % 3600) / 60); s = e % 60
	return civil_from_days(d) "T" sprintf("%02d:%02d:%02d", h, mi, s)
}
AWKLIB

# awk 不允许"-f 库 + 命令行程序文本"（命令行程序会被静默忽略，已实测），
# 因此把库并进每个程序文本，一起传给 awk。
AWKLIB=$(cat "$TMP/lib.awk")

# ── --explain：读人读日志（唯一读 .log 的功能）──────────────────────────
if [ -n "$EXPLAIN" ]; then
	found=0
	for f in "$DIR"/A-*.log "$DIR"/B-*.log; do
		[ -f "$f" ] || continue
		grep -q -- "$EXPLAIN" "$f" 2>/dev/null || continue
		found=1
		printf '══ %s ══\n' "${f##*/}"
		awk -v needle="$EXPLAIN" '
			{ if (!on && index($0, needle)) on = 1
			  if (on) { if (n > 0 && ($0 ~ /^共 / || $0 ~ /^退出码=/)) { print; exit } print; n++ } }
		' "$f"
	done
	[ "$found" = 1 ] || printf '在 %s 的人读日志里找不到 %s\n' "$DIR" "$EXPLAIN" >&2
	exit 0
fi

# ── 选文件 ──────────────────────────────────────────────────────────────
# 清单写进临时文件、用 while-read 迭代：`for f in $FILES` 会按空白分词，--dir 含空格时
# 每条路径都被拆成两个不存在的路径（实测：报"没有运行记录"并 exit 2）。
: >"$TMP/rep_files.list"
: >"$TMP/legacy_files.list"
for f in "$DIR"/[AB]-[0-9]*.jsonl; do
	[ -f "$f" ] || continue
	base=${f##*/}
	ddir=${base%%-*}
	ddate=${base#*-}; ddate=${ddate%.jsonl}
	case "$ddate" in
		[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]) ;;
		*) continue ;;
	esac
	[ -n "$DIRFILTER" ] && [ "$ddir" != "$DIRFILTER" ] && continue
	if [ "$ddate" \< "$SINCE" ] || [ "$ddate" \> "$UNTIL" ]; then continue; fi
	printf '%s\n' "$f" >>"$TMP/rep_files.list"
done

for f in "$DIR"/legacy/*.json; do
	[ -f "$f" ] || continue
	ldir=${f##*/}
	case "$ldir" in
		A[-_.]*|*[-_.]A[-_.]*) ldir=A ;;
		B[-_.]*|*[-_.]B[-_.]*) ldir=B ;;
		*) ldir="?" ;;
	esac
	[ -n "$DIRFILTER" ] && [ "$ldir" != "$DIRFILTER" ] && continue
	printf '%s\n' "$f" >>"$TMP/legacy_files.list"
done

cat "$TMP/rep_files.list" "$TMP/legacy_files.list" >"$TMP/all_files.list"
NFILES=$(awk 'END{print NR+0}' "$TMP/all_files.list")

# ── 解析报告 → 统一 TSV ─────────────────────────────────────────────────
# 报告流是 --report 的 pretty-print 原样追加：每条以单独一行的 "}" 结束。
# 读取时可能撞上正在写入的半条，所以先截到最后一个完整的 "}"，再交给 jq。
# （直接 jq 整文件会在半条上报 parse error 并**丢弃全部记录**，已用真实数据实测。）
: >"$TMP/all.tsv"
TORN_FILES=0
BADJSON_FILES=0

while IFS= read -r f; do
	[ -s "$f" ] || continue
	base=${f##*/}
	case "$base" in
		A[-_.]*|*[-_.]A[-_.]*) rdir=A ;;
		B[-_.]*|*[-_.]B[-_.]*) rdir=B ;;
		*) rdir="?" ;;
	esac

	total_lines=$(awk 'END{print NR+0}' "$f")
	last_ok=$(awk '/^\}$/{n=NR} END{print n+0}' "$f")
	[ "$last_ok" -lt "$total_lines" ] && TORN_FILES=$((TORN_FILES + 1))

	out=$(awk -v n="$last_ok" 'NR<=n' "$f" | jq -rc --arg d "$rdir" '
		try (
			. as $r
			| ( [ "R", ($r.startedAt), $d, (($r.exitCode // 0) | tostring),
			      (($r.summary.total // 0) | tostring), (($r.summary.ok // 0) | tostring),
			      (($r.summary.failed // 0) | tostring), (($r.summary.skipped // 0) | tostring),
			      (($r.summary.elapsedMs // 0) | tostring), (($r.to // "")), (($r.kind // "")),
			      (($r.version // "")), (if $r.plan then "1" else "0" end) ] | @tsv ),
			  ( $r.items[]? | [ "N", ($r.startedAt), $d, (.node // ""), (.path // ""),
			      (.outcome // ""), (.skipReason // ""), (if .migrationDone then "1" else "0" end),
			      (.failedAt // ""), ((.elapsedMs // 0) | tostring), (.error // "") ] | @tsv )
		) catch "PARSE_FAIL"
	' 2>"$TMP/jqerr")
	rc=$?
	if [ "$rc" -ne 0 ]; then
		BADJSON_FILES=$((BADJSON_FILES + 1))
		printf '%s: 警告：%s 解析中断（jq 退出码 %s）：%s\n' \
			"$PROG" "$base" "$rc" "$(head -1 "$TMP/jqerr")" >&2
	fi
	[ -n "$out" ] || continue
	printf '%s\n' "$out" >>"$TMP/all.tsv"
done <"$TMP/all_files.list"

# epoch + 窗口 + 去重（同一 方向+秒 只算一次；legacy 与报告流的重叠在这里消掉）
# 列 1 是**墙钟域** epoch（报告自己写的本地时间），窗口筛选/去重/缺口网格都用它；
# 真 epoch（减掉 startedAt 自带的时区偏移）另存到 utc_of.tsv，只给"数据新鲜度"用。
: >"$TMP/utc_of.tsv"
awk -F'\t' -v utcout="$TMP/utc_of.tsv" -v locoff="$OFF" "$AWKLIB"'
	BEGIN { OFS = "\t" }
	{
		if ($1 == "PARSE_FAIL") { pf++; next }
		ep = iso2ep($2)
		if (ep < 0) { bad++; next }
		uep = true_ep($2, locoff)
		if (offbad && !($2 in offwarn)) {
			offwarn[$2] = 1
			printf "%s: 警告：startedAt 缺少可解析的时区偏移（%s），按本机墙钟（偏移 %d 秒）处理\n", "'"$PROG"'", $2, locoff > "/dev/stderr"
		}
		if (uep < 0) uep = ep
		$2 = substr($2, 1, 19)               # 下游只认墙钟的 19 个字符
		key = $3 "|" $2
		if ($1 == "R") {
			if (key in seen) { dup++; dupmark[key] = 1; next }
			seen[key] = 1; dupmark[key] = 0
			printf "%d\t%s\n", ep, $0
			print (key "\t" uep) > utcout
			next
		}
		if ((key in dupmark) && dupmark[key] == 1) { next }
		printf "%d\t%s\n", ep, $0
	}
	END { printf "META\tdup\t%d\nMETA\tbadfield\t%d\n", dup+0, bad+0 }
' "$TMP/all.tsv" >"$TMP/kept.tsv"

SINCE_EP=$(awk -v s="$SINCE" "$AWKLIB"'BEGIN{print date2ep(s)}')
UNTIL_EP=$(awk -v s="$UNTIL" "$AWKLIB"'BEGIN{e=date2ep(s); print (e>0 ? e+86399 : 9999999999)}')
awk -F'\t' -v a="$SINCE_EP" -v b="$UNTIL_EP" '$1>=a && $1<=b' "$TMP/kept.tsv" >"$TMP/win.tsv"

awk -F'\t' '$2=="R"' "$TMP/win.tsv" >"$TMP/runs_raw.tsv"
awk -F'\t' '$2=="N"{ for (i=2;i<=NF;i++) printf "%s%s", $i, (i<NF ? "\t" : "\n") }' "$TMP/win.tsv" >"$TMP/nodes_raw.tsv"

PARSEFAIL_LINES=$(awk -F'\t' '$1=="PARSE_FAIL"{n++} END{print n+0}' "$TMP/all.tsv")
DUP_ROWS=$(awk -F'\t' '$1=="META" && $2=="dup"{print $3+0}' "$TMP/kept.tsv")
BADFIELD=$(awk -F'\t' '$1=="META" && $2=="badfield"{print $3+0}' "$TMP/kept.tsv")

if [ ! -s "$TMP/runs_raw.tsv" ]; then
	printf '\n%s: 窗口 %s → %s 内没有运行记录（扫描了 %s 个报告文件）\n' "$PROG" "$SINCE" "$UNTIL" "$NFILES"
	printf '提示：换窗口（--days / --since）或确认 --dir 指向日志目录。\n'
	exit 2
fi

# ── 运行的路径分类 ──────────────────────────────────────────────────────
# runs2.tsv 列：1 ep 2 R 3 ts 4 dir 5 exit 6 total 7 ok 8 failed 9 skipped
#               10 elapsed 11 to 12 kind 13 version 14 plan 15 pathclass 16 ncount
# nodes_raw.tsv 列：1 N 2 ts 3 dir 4 node 5 path 6 outcome 7 skipReason
#               8 migrationDone 9 failedAt 10 elapsed 11 error
awk -F'\t' '
	FILENAME == ARGV[1] {                      # nodes
		k = $3 "|" $2
		t[k]++
		if ($5 == "source") s[k]++; else if ($5 == "verify-only") v[k]++; else o[k]++
		next
	}
	{                                          # runs
		k = $4 "|" $3
		if (t[k] == 0) pc = "none"
		else if (s[k] == t[k]) pc = "source"
		else if (v[k] == t[k]) pc = "verify-only"
		else pc = "mixed"
		printf "%s\t%s\t%d\n", $0, pc, t[k]+0
	}
' "$TMP/nodes_raw.tsv" "$TMP/runs_raw.tsv" >"$TMP/runs2.tsv"

# ── 预演（--plan）排除 ──────────────────────────────────────────────────
# tick-win.sh 的 DRY_RUN=1 走 --plan（历史产物里预演也写报告流）。预演项是 planned：既不计 ok
# 也不计 failed/skipped，计进来会打破"台次 = ok + failed + skipped"，还会造出假的"连续同向真搬"、
# 把往返均耗时拉低。运行/台次/往返/耗时一律排除预演；台账对账与缺口网格仍保留预演行
# （否则预演那条台账会变成"只在台账"的假告警）。
awk -F'\t' '$14 == "1"{print $4 "|" $3}' "$TMP/runs2.tsv" >"$TMP/plan_keys.txt"
PLAN_RUNS=$(awk 'END{print NR+0}' "$TMP/plan_keys.txt")
PLAN_ONLY=$(awk -F'\t' '$14 != "1"{n++} END{print n+0}' "$TMP/runs2.tsv")
if [ "$PLAN_RUNS" -gt 0 ] && [ "$PLAN_ONLY" -eq 0 ]; then
	die "窗口 $SINCE → $UNTIL 内只有 $PLAN_RUNS 次预演（--plan），没有可真搬的运行记录"
fi
if [ "$PLAN_RUNS" -gt 0 ]; then
	awk -F'\t' 'NR == FNR{k[$0]=1; next} !(($3 "|" $2) in k)' \
		"$TMP/plan_keys.txt" "$TMP/nodes_raw.tsv" >"$TMP/nodes_np.tsv"
	mv "$TMP/nodes_np.tsv" "$TMP/nodes_raw.tsv"
fi

# 运行内路径不一致（= "一台在对岸、两台在这边"的中间态）
awk -F'\t' '{k=$3"|"$2; if ((k in p) && $5 != p[k]) mix[k]=1; p[k]=$5}
	END{for (x in mix) print x}' "$TMP/nodes_raw.tsv" >"$TMP/mixed_path.txt"

# ── 筛选 ────────────────────────────────────────────────────────────────
if [ "$EXCLUDE_VERIFY" = 1 ]; then
	awk -F'\t' '$15=="source"' "$TMP/runs2.tsv" >"$TMP/runs3.tsv"
	awk -F'\t' 'FILENAME==ARGV[1]{k[$4"|"$3]=1;next} (($3"|"$2) in k)' \
		"$TMP/runs3.tsv" "$TMP/nodes_raw.tsv" >"$TMP/nodes3.tsv"
	mv "$TMP/runs3.tsv" "$TMP/runs2.tsv"
	mv "$TMP/nodes3.tsv" "$TMP/nodes_raw.tsv"
fi
if [ -n "$NODE" ]; then
	awk -F'\t' -v n="$NODE" '$4==n' "$TMP/nodes_raw.tsv" >"$TMP/nodes3.tsv"
	# 命中 0 台就停下：台次/危险失败全会是 0，判决却可能给"通过"（止损线的假通过）。
	[ -s "$TMP/nodes3.tsv" ] || die "--node $NODE 在窗口 $SINCE → $UNTIL 内没有任何台次记录（换窗口/--dir，或去掉 --exclude-verify）"
	mv "$TMP/nodes3.tsv" "$TMP/nodes_raw.tsv"
fi

# ── 统计 ────────────────────────────────────────────────────────────────
# 预演次数按**筛选后**的运行集重算，与真正被排除的条数一致（前面的值还含 --exclude-verify 要丢的）。
PLAN_RUNS=$(awk -F'\t' '$14 == "1"{n++} END{print n+0}' "$TMP/runs2.tsv")
NOW=$(date +%s)
awk -F'\t' -v now="$NOW" '
	FILENAME == ARGV[1] { uep[$1] = $2 + 0; next }   # utc_of.tsv：dir|墙钟 → 真 epoch
	$14 == "1" { next }                            # 预演不算运行
	{
		n++
		if ($15 == "source") rs++; else if ($15 == "verify-only") rv++; else ro++
		e = $5 + 0
		if (e == 0) c0++; else if (e == 1) c1++; else if (e == 2) c2++; else if (e == 3) c3++; else cx++
		nr += $6; ok += $7; fl += $8; sk += $9
		if ($15 == "source") { rok += $7; rfl += $8 }
		k = $4 "|" $3
		e = (k in uep) ? uep[k] : $1      # 新鲜度要真 epoch（报告自带偏移）
		if (e > last) { last = e; lastts = $3; lastdir = $4 }
		if ($13 != "") ver[$13]++
	}
	END {
		printf "runs\t%d\n", n
		printf "runs_source\t%d\nruns_verify\t%d\nruns_other\t%d\n", rs+0, rv+0, ro+0
		printf "noderuns\t%d\nok\t%d\nfailed\t%d\nskipped\t%d\n", nr+0, ok+0, fl+0, sk+0
		printf "rate\t%.2f\n", ((ok+fl) > 0 ? ok*100/(ok+fl) : 0)
		printf "rate_real\t%.2f\n", ((rok+rfl) > 0 ? rok*100/(rok+rfl) : 0)
		printf "skip_rate\t%.2f\n", ((ok+fl+sk) > 0 ? sk*100/(ok+fl+sk) : 0)
		printf "exit0\t%d\nexit1\t%d\nexit2\t%d\nexit3\t%d\nexitx\t%d\n", c0+0, c1+0, c2+0, c3+0, cx+0
		printf "last_ts\t%s\nlast_dir\t%s\nlast_ep\t%d\nage_min\t%d\n", lastts, lastdir, last, (now-last)/60
		for (v in ver) printf "version\t%s=%d\n", v, ver[v]
	}
' "$TMP/utc_of.tsv" "$TMP/runs2.tsv" >"$TMP/st_run.txt"

awk -F'\t' '
	{
		total++
		if ($6 == "ok") ok++; else if ($6 == "failed") fl++; else if ($6 == "skipped") sk++
		pn[$4]++; if ($6 == "ok") pnok[$4]++
		if ($8 == "1" && $6 == "failed") { dang++; dlist = dlist " " $3 "/" $4 }
		if ($6 == "failed") {
			if ($9 != "") fa[$9]++
			e = $11
			gsub(/[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/, "<IP>", e)
			gsub(/[0-9]+/, "<N>", e)
			if (length(e) > 120) e = substr(e, 1, 120)
			ck = $9 "||" e
			fc[ck]++
			if (!(ck in ffirst)) { ffirst[ck] = $3 "/" $4; fsample[ck] = $11 }
			flast[ck] = $3 "/" $4
		}
		if ($7 != "") sr[$7]++
	}
	END {
		printf "nodes\t%d\nnok\t%d\nnfailed\t%d\nnskipped\t%d\n", total+0, ok+0, fl+0, sk+0
		printf "dangerous\t%d\ndangerous_list\t%s\n", dang+0, (dang > 0 ? dlist : "无")
		for (x in fa) printf "failedat\t%s\t%d\n", x, fa[x]
		for (x in fc) printf "cluster\t%d\t%s\t%s\t%s\t%s\n", fc[x], x, ffirst[x], flast[x], fsample[x]
		for (x in sr) printf "skipreason\t%s\t%d\n", x, sr[x]
		for (x in pn) printf "pernode\t%s\t%d\t%d\n", x, pn[x], pnok[x]+0
	}
' "$TMP/nodes_raw.tsv" >"$TMP/st_node.txt"

# 往返配对（只看真搬；必须先按时间排序，否则按文件顺序配对会得出荒谬结果）
RT=$(sort -k1,1n "$TMP/runs2.tsv" | awk -F'\t' '
	$15 != "source" || $14 == "1" { next }
	{ n++; dir[n] = $4; ts[n] = $3; nd[n] = $1; el[n] = $10 }
	END {
		comp = 0; same = 0
		for (i = 1; i < n; i++) {
			if (dir[i] == dir[i+1]) { same++; if (same <= 5) samelist = samelist " " ts[i+1] "/" dir[i+1] }
			if (dir[i] == "A" && dir[i+1] == "B") {
				comp++
				dt = (nd[i+1] - nd[i]) * 1000 + el[i+1]   # nd 是秒、el 是毫秒；原来的 nd+el-nd 混了单位
				if (dt > 0) { m++; s += dt }
			}
		}
		printf "complete\t%d\nsame_dir\t%d\nsame_list\t%s\ntail\t%s\nreal_runs\t%d\n",
			comp+0, same+0, samelist, (n > 0 ? ts[n] "/" dir[n] : "-"), n+0
		printf "rt_avg_s\t%.1f\n", (m > 0 ? s/m/1000 : 0)
	}')
printf '%s\n' "$RT" >"$TMP/rt.txt"

# 缺口：按时间网格算（什么都没留下的运行只在这里现形）
# 第一个输入文件是"已解释缺口"登记表（一行一条：<方向 A|B|*> <时隙 ISO> [说明]），
# 不存在时用 /dev/null 占位，这样 ARGV[1] 恒定是登记表。登记表用空格分列，不是 tab。
# 时隙一律用**墙钟域**（iso_of($1)，即运行当时的本地墙钟），与台账/文件名同一域；
# 所以登记表里的时刻照抄报告里显示的那一串即可，不要换算成 UTC。
GAPS_FILE=/dev/null
GAPS_SHOW="未找到 $DIR/known-gaps.txt"
if [ -n "$KNOWN_GAPS" ]; then
	# 显式指定的登记表打不开就停下：awk 打不开只会让该段空白、缺口回 0，缺口判据被静默关掉，
	# 却仍可能给"通过"（实测 --known-gaps /nonexistent 时退出码为 0）。
	[ -f "$KNOWN_GAPS" ] && [ -r "$KNOWN_GAPS" ] || die "--known-gaps 指定的文件不存在或不可读: $KNOWN_GAPS"
	GAPS_FILE=$KNOWN_GAPS; GAPS_SHOW=$KNOWN_GAPS
elif [ -f "$DIR/known-gaps.txt" ]; then GAPS_FILE=$DIR/known-gaps.txt; GAPS_SHOW=$GAPS_FILE; fi

GAP=$(awk -F'\t' "$AWKLIB"'
	FILENAME == ARGV[1] {
		sub(/^[ \t]+/, ""); sub(/[ \t]+$/, "")
		if ($0 == "" || $0 ~ /^#/) next
		split($0, a, /[ \t]+/)
		kd = a[1]; kts = a[2]
		if (kts == "" || kts !~ /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}$/) {
			printf "known-gaps: 忽略无法解析的行: %s\n", $0 > "/dev/stderr"
			next
		}
		if (kd == "*") { expl["A", kts] = 1; expl["B", kts] = 1 }
		else expl[kd, kts] = 1
		nreg++
		next
	}
	function slotbase(d, e) { return (d == "B") ? int((e - 420) / 900) * 900 + 420 : int(e / 900) * 900 }
	{
		d = $4; e = $1
		if (!(d in first) || e < first[d]) first[d] = e
		if (e > last[d]) last[d] = e
		cnt[d]++
		obs[d, ++on[d]] = e
	}
	END {
		for (dd in cnt) {
			base = slotbase(dd, first[dd])
			for (i = 1; i <= on[dd]; i++) {
				sl = slotbase(dd, obs[dd, i])
				if (obs[dd, i] - sl > 450) sl += 900
				if ((dd, sl) in fill) extra++
				else { fill[dd, sl] = 1; nfilled++ }
			}
			nslots = 0; miss = 0; misslist = ""
			nexpl = 0; expllist = ""
			for (s = base; s <= last[dd]; s += 900) {
				nslots++
				if (!((dd, s) in fill)) {
					if ((dd, iso_of(s)) in expl) { nexpl++; if (nexpl <= 8) expllist = expllist " " iso_of(s) }
					else { miss++; if (miss <= 8) misslist = misslist " " iso_of(s) }
				}
			}
			printf "gap_dir\t%s\t%d\t%d\t%d\t%s\t%d\t%s\n", dd, nslots, cnt[dd], miss, misslist, nexpl, expllist
			tot_exp += nslots; tot_miss += miss; tot_expl += nexpl
			for (i = 1; i <= on[dd]; i++) {
				sl = slotbase(dd, obs[dd, i])
				if (obs[dd, i] - sl > 450) sl += 900
				dev = obs[dd, i] - sl; if (dev < 0) dev = -dev
				if (dev > 120) { un++; if (un <= 5) unlist = unlist " " iso_of(obs[dd, i]) "/" dd "(偏" dev "s)" }
			}
		}
		printf "gap_total\t%d\ngap_explained\t%d\ngap_explained_list\t%s\ngap_exp\t%d\ngap_filled\t%d\ngap_extra\t%d\nunaligned\t%d\nunaligned_list\t%s\n",
			tot_miss+0, tot_expl+0, expllist, tot_exp+0, nfilled+0, extra+0, un+0, unlist
	}
' "$GAPS_FILE" "$TMP/runs2.tsv")
printf '%s\n' "$GAP" >"$TMP/gap.txt"

# 台账交叉校验：两边都用**墙钟域**——报告 startedAt 的 19 个字符 vs 台账第 1 列，两者都由
# 同一台执行机的本地时钟产生。台账 TS 在启动 nodeferry 之前取，秒边界上会差 1 秒（真实产物实测
# 03:59:19 vs 03:59:20），所以按 ±TOL_SEC 容差配对；comm 逐字比对会把每次跨秒都算成一对假的
# "只在台账 / 只在报告"。也别把台账时间减本机偏移去凑"真 epoch"：台账里跨时区切换前后的行
# 分属两个墙钟域，减 OFF 会把 UTC 时期那些行整体推错 8 小时（真实产物实测：96 行里 32 行配不上）。
TALLY="$DIR/tally.tsv"
: >"$TMP/tally_keys.txt"
TALLY_ROWS=0
if [ -f "$TALLY" ]; then
	awk -F'\t' -v a="$SINCE_EP" -v b="$UNTIL_EP" "$AWKLIB"'
		{ w = iso2ep(substr($1,1,19)); if (w < a || w > b) next
		  printf "%s\t%d\t%s\n", $2, w, substr($1,1,19) }
	' "$TALLY" | sort -k1,1 -k2,2n >"$TMP/tally_keys.txt"
	TALLY_ROWS=$(awk 'END{print NR+0}' "$TMP/tally_keys.txt")
fi
awk -F'\t' '{printf "%s\t%d\t%s\n", $4, $1, $3}' "$TMP/runs2.tsv" | sort -k1,1 -k2,2n >"$TMP/report_keys.txt"
awk -F'\t' -v tol="$TOL_SEC" '
	FILENAME == ARGV[1] { tn++; td[tn] = $1; tw[tn] = $2 + 0; ts[tn] = $3; next }
	{ rn++; rd[rn] = $1; rw[rn] = $2 + 0; rs[rn] = $3 }
	END {
		i = 1; j = 1
		while (i <= tn && j <= rn) {
			if (td[i] < rd[j] || (td[i] == rd[j] && tw[i] < rw[j] - tol)) {
				to++; if (to <= 4) tolist = tolist " " td[i] "|" ts[i]; i++
			} else if (rd[j] < td[i] || (rd[j] == td[i] && rw[j] < tw[i] - tol)) {
				ro++; if (ro <= 4) rolist = rolist " " rd[j] "|" rs[j]; j++
			} else { i++; j++ }
		}
		while (i <= tn) { to++; if (to <= 4) tolist = tolist " " td[i] "|" ts[i]; i++ }
		while (j <= rn) { ro++; if (ro <= 4) rolist = rolist " " rd[j] "|" rs[j]; j++ }
		printf "tally_only\t%d\ntally_only_list\t%s\nreport_only\t%d\nreport_only_list\t%s\n", to+0, tolist, ro+0, rolist
	}
' "$TMP/tally_keys.txt" "$TMP/report_keys.txt" >"$TMP/tally_cmp.txt"
TALLY_ONLY=$(awk -F'\t' '$1=="tally_only"{print $2+0}' "$TMP/tally_cmp.txt")
REPORT_ONLY=$(awk -F'\t' '$1=="report_only"{print $2+0}' "$TMP/tally_cmp.txt")
TALLY_ONLY_LIST=$(awk -F'\t' '$1=="tally_only_list"{print $2}' "$TMP/tally_cmp.txt")
REPORT_ONLY_LIST=$(awk -F'\t' '$1=="report_only_list"{print $2}' "$TMP/tally_cmp.txt")

# ── 耗时 ────────────────────────────────────────────────────────────────
awk -F'\t' '$15=="source" && $14!="1"{print $10}' "$TMP/runs2.tsv" >"$TMP/e_real.txt"
awk -F'\t' '$15=="verify-only" && $14!="1"{print $10}' "$TMP/runs2.tsv" >"$TMP/e_ver.txt"
awk -F'\t' '{print $10}' "$TMP/nodes_raw.tsv" >"$TMP/e_node.txt"

pct() {
	sort -n "$1" 2>/dev/null | awk '
		{ v[NR] = $1 }
		END {
			if (NR == 0) { print "0 - - -"; exit }
			i50 = int((NR+1)*0.5); if (i50 < 1) i50 = 1
			i90 = int((NR+1)*0.9); if (i90 > NR) i90 = NR
			printf "%d %.1f %.1f %.1f\n", NR, v[i50]/1000, v[i90]/1000, v[NR]/1000
		}'
}
E_REAL=$(pct "$TMP/e_real.txt")
E_VER=$(pct "$TMP/e_ver.txt")
E_NODE=$(pct "$TMP/e_node.txt")

# 趋势：真搬运行按**时间中点**对半比 p50。按条数对半会在丢一条报告时整体搬家，
# 时间中点不会，因此判据更稳。
TREND=$(sort -k1,1n "$TMP/runs2.tsv" | awk -F'\t' '$15=="source" && $14!="1"{print $1"\t"$10}' | awk -F'\t' '
	function isort(v, n,   i, j, x) {
		for (i = 2; i <= n; i++) { x = v[i]; j = i - 1; while (j >= 1 && v[j] > x) { v[j+1] = v[j]; j-- } v[j+1] = x }
	}
	{ n++; ep[n] = $1 + 0; e[n] = $2 + 0
	  if (n == 1 || ep[n] < lo) lo = ep[n]
	  if (n == 1 || ep[n] > hi) hi = ep[n] }
	END {
		if (n < 8) { print "0 0 0 - - -"; exit }
		mid = (lo + hi) / 2
		for (i = 1; i <= n; i++) { if (ep[i] < mid) a[++na] = e[i]; else b[++nb] = e[i] }
		if (na == 0 || nb == 0) { print n, na+0, nb+0, "-", "-", "-"; exit }
		isort(a, na); isort(b, nb)
		p1 = a[int((na+1)*0.5)]; p2 = b[int((nb+1)*0.5)]
		printf "%d %d %d %.1f %.1f %.1f\n", n, na, nb, p1/1000, p2/1000, (p2-p1)*100/p1
	}')

val() { awk -F'\t' -v k="$1" '$1==k{print $2; exit}' "$2"; }
vals() { awk -F'\t' -v k="$1" '$1==k{for(i=2;i<=NF;i++) printf "%s%s", (i>2?"\t":""), $i; print ""; exit}' "$2"; }

# ── 输出（终端文本）──────────────────────────────────────────────────────
R_RUNS=$(val runs "$TMP/st_run.txt");            R_RUNS=${R_RUNS:-0}
R_SRC=$(val runs_source "$TMP/st_run.txt");      R_SRC=${R_SRC:-0}
R_VER=$(val runs_verify "$TMP/st_run.txt");      R_VER=${R_VER:-0}
R_OTH=$(val runs_other "$TMP/st_run.txt");       R_OTH=${R_OTH:-0}
N_NODES=$(val nodes "$TMP/st_node.txt");         N_NODES=${N_NODES:-0}
N_OK=$(val nok "$TMP/st_node.txt");              N_OK=${N_OK:-0}
N_FAILED=$(val nfailed "$TMP/st_node.txt");      N_FAILED=${N_FAILED:-0}
N_SKIP=$(val nskipped "$TMP/st_node.txt");       N_SKIP=${N_SKIP:-0}
DANG=$(val dangerous "$TMP/st_node.txt");        DANG=${DANG:-0}
DANGL=$(vals dangerous_list "$TMP/st_node.txt")
RATE=$(val rate "$TMP/st_run.txt");              RATE=${RATE:-0}
RATE_REAL=$(val rate_real "$TMP/st_run.txt");    RATE_REAL=${RATE_REAL:-0}
SKIPRATE=$(val skip_rate "$TMP/st_run.txt");     SKIPRATE=${SKIPRATE:-0}
LAST_TS=$(val last_ts "$TMP/st_run.txt")
LAST_DIR=$(val last_dir "$TMP/st_run.txt")
AGE=$(val age_min "$TMP/st_run.txt");            AGE=${AGE:-0}
GAP_TOTAL=$(val gap_total "$TMP/gap.txt");       GAP_TOTAL=${GAP_TOTAL:-0}

sec() { printf '\n── %s ────────────────────────────────────────────────\n' "$1"; }
kv()  { if [ -n "${2:-}" ]; then printf '  %s：%s\n' "$1" "$2"; else printf '  %s\n' "$1"; fi; }

printf 'nodeferry 定时摆渡统计   窗口 %s → %s   生成于 %s（分析机本地时间）\n' \
	"$SINCE" "$UNTIL" "$(date '+%Y-%m-%d %H:%M:%S')"
printf '扫描 %s 个文件（报告流 + legacy；%s）｜ 台账 %s 行 ｜ 分析机 %s\n' \
	"$NFILES" "$([ "$EXCLUDE_VERIFY" = 1 ] && echo '仅统计真搬' || echo '含仅验收')" \
	"$TALLY_ROWS" "$(hostname 2>/dev/null || echo -)"
[ -n "$DIRFILTER" ] && printf '方向筛选：%s\n' "$DIRFILTER"
if [ -n "$NODE" ]; then printf '节点筛选：%s（只影响台次级统计）\n' "$NODE"; fi

sec "总览"
kv "运行次数" "$R_RUNS 次（真搬 $R_SRC ／ 仅验收 $R_VER ／ 其他 $R_OTH）"
kv "台次" "$N_NODES（ok $N_OK ／ failed $N_FAILED ／ skipped $N_SKIP）"
kv "运行成功率" "$RATE%（跳过不计入分母，判据 ≥$TH_SUCCESS%）"
kv "真搬成功率" "$RATE_REAL%（只看 path=source）"
kv "危险失败" "$DANG（migrationDone=true 的失败，判据 =0）$([ "$DANG" != 0 ] && printf '　← %s' "$DANGL")"
kv "退出码分布" "0:$(val exit0 "$TMP/st_run.txt" || echo 0)　1:$(val exit1 "$TMP/st_run.txt" || echo 0)　2:$(val exit2 "$TMP/st_run.txt" || echo 0)　3:$(val exit3 "$TMP/st_run.txt" || echo 0)　（1 失败／2 用法错误／3 未执行）"
kv "最近一次运行" "$LAST_TS（$LAST_DIR 方向）→ $AGE 分钟前"
if [ "$AGE" -lt -60 ] 2>/dev/null; then
	kv "  ⚠ 时钟" "末次运行时间晚于本机时钟，分析机时钟可能不准，新鲜度无意义"
fi

sec "往返完整性"
kv "完整往返" "$(val complete "$TMP/rt.txt") 次（A 真搬后紧跟 B 真搬；平均一轮 $(val rt_avg_s "$TMP/rt.txt") 秒）"
S=$(vals same_list "$TMP/rt.txt")
kv "连续同向真搬" "$(val same_dir "$TMP/rt.txt") 次$([ -n "$S" ] && printf '　←%s' "$S")"
kv "末尾悬挂" "$(val tail "$TMP/rt.txt")"
if [ -s "$TMP/mixed_path.txt" ]; then
	kv "运行内路径" "不一致 $(awk 'END{print NR+0}' "$TMP/mixed_path.txt") 次（存在一台在对岸、两台在这边的残留）"
else
	kv "运行内路径" "每次运行内三台路径一致"
fi

sec "耗时"
kv "运行级 真搬" "$(printf '%s' "$E_REAL" | awk '{printf "n=%s　p50 %ss　p90 %ss　max %ss", $1,$2,$3,$4}')"
kv "运行级 仅验收" "$(printf '%s' "$E_VER" | awk '{printf "n=%s　p50 %ss　p90 %ss　max %ss", $1,$2,$3,$4}')"
kv "台次级" "$(printf '%s' "$E_NODE" | awk '{printf "n=%s　p50 %ss　p90 %ss　max %ss", $1,$2,$3,$4}')"
printf '%s' "$TREND" | awk -v t="$TH_DEGRADE" '{
	if ($1 == 0) printf "  %s：样本不足（真搬 < 8 次，不下结论）\n", "耗时趋势"
	else printf "  %s：前半 p50 %ss（n=%s）→ 后半 p50 %ss（n=%s）（%+.1f%%，判据 ≤%s%%）\n", "耗时趋势", $4, $2, $5, $3, $6, t
}'
SLOW=$(sort -k10,10 -nr "$TMP/runs2.tsv" | awk -F'\t' '$15=="source" && $14!="1"{printf "%s %s %.1fs　", $3, $4, $10/1000}' | cut -c1-90)
kv "最慢几次" "$SLOW"

sec "失败与跳过"
if [ "$N_FAILED" = 0 ]; then
	kv "失败" "无"
else
	kv "失败" "$N_FAILED 台次"
	awk -F'\t' '$1=="failedat"{printf "      %s：%s 次\n", $2, $3}' "$TMP/st_node.txt"
	awk -F'\t' '$1=="cluster"{ split($3, p, "[|][|]"); printf "      ×%s　失败点 %s\n        错误：%s\n        首次 %s，末次 %s\n", $2, (p[1]==""?"-":p[1]), (p[2]==""?"(无错误文本)":p[2]), $4, $5 }' "$TMP/st_node.txt"
fi
if [ "$N_SKIP" = 0 ]; then
	kv "跳过" "无"
else
	kv "跳过" "$N_SKIP 台次（跳过率 $SKIPRATE%，判据 <$TH_SKIP%）"
	awk -F'\t' '$1=="skipreason"{printf "      %s：%s 次\n", $2, $3}' "$TMP/st_node.txt"
fi
kv "危险失败" "$([ "$DANG" = 0 ] && echo 无 || printf '%s 处%s' "$DANG" "$DANGL")"

sec "时序与缺口"
kv "期望时隙" "$(val gap_exp "$TMP/gap.txt") 次（以首末次运行为区间；A :00/:15/:30/:45，B :07/:22/:37/:52）"
awk -F'\t' '$1=="gap_dir"{printf "      %s 方向：期望 %s，实际 %s，缺口 %s%s%s\n", $2, $3, $4, $5, ($5>0 ? "　←"$6 : ""), ($7>0 ? "　(另有 " $7 " 处已解释：" $8 ")" : "")}' "$TMP/gap.txt"
kv "缺口合计" "$GAP_TOTAL 处（未解释）"
kv "已登记缺口" "$(val gap_explained "$TMP/gap.txt") 处（$GAPS_FILE，不计入判决）$(vals gap_explained_list "$TMP/gap.txt")"
kv "时隙对账" "期望 $(val gap_exp "$TMP/gap.txt") = 被占用 $(val gap_filled "$TMP/gap.txt") + 缺口 $GAP_TOTAL；实际运行比被占用多 $(val gap_extra "$TMP/gap.txt") 次（挤在同一时隙的手工/补跑）"
kv "未对齐运行" "$(val unaligned "$TMP/gap.txt") 次（偏离期望时隙超过 ${ALIGN_SEC}s）$(vals unaligned_list "$TMP/gap.txt")"

sec "逐节点"
awk -F'\t' '$1=="pernode"{printf "  %-16s %6s 台次　成功 %6s　成功率 %6.2f%%\n", $2, $3, $4, ($3>0 ? $4*100/$3 : 0)}' \
	"$TMP/st_node.txt" | sort

sec "数据质量"
kv "报告去重" "丢弃 $DUP_ROWS 条重复（按 方向+秒 归一化后）"
kv "解析问题" "不完整尾部的文件 $TORN_FILES 个　／　解析中断 $BADJSON_FILES 个　／　坏行 $PARSEFAIL_LINES 条"
kv "台账 vs 报告" "台账 $TALLY_ROWS 行　／　报告 $R_RUNS 条（按 ±${TOL_SEC} 秒容差配对：台账 TS 在启动 nodeferry 之前取，跨秒差 1 秒属正常）"
kv "  只在台账" "$TALLY_ONLY 条（有退出码但没有报告的运行）$TALLY_ONLY_LIST"
kv "  只在报告" "$REPORT_ONLY 条（内联形态等没有台账的那一段）$REPORT_ONLY_LIST"
kv "预演排除" "$PLAN_RUNS 次（--plan 报告不计入运行/台次/往返/耗时；台账对账与缺口网格仍保留）"
awk -F'\t' '$1=="version"{printf "  报告版本：%s\n", $2}' "$TMP/st_run.txt"

sec "判决"
fail=""
warn=""
if [ "$(printf '%s' "$RATE" | awk -v t="$TH_SUCCESS" '{print ($1+0 < t+0) ? 1 : 0}')" = 1 ]; then
	fail="$fail ｜ 成功率 $RATE% < $TH_SUCCESS%"
fi
[ "$DANG" != 0 ] && fail="$fail ｜ 危险失败 $DANG ≠ 0"
if [ "$(printf '%s' "$SKIPRATE" | awk -v t="$TH_SKIP" '{print ($1+0 >= t+0) ? 1 : 0}')" = 1 ]; then
	fail="$fail ｜ 跳过率 $SKIPRATE% ≥ $TH_SKIP%"
fi
if [ "$AGE" -gt "$TH_FRESH_MIN" ] 2>/dev/null; then
	fail="$fail ｜ 最近一次运行 $AGE 分钟前 > $TH_FRESH_MIN 分钟"
fi
# AGE 为负 = 末次运行时间晚于本机时钟（执行机与分析机不在同一台、时区/时钟不一致时会出现）：
# 此时"新鲜度"不可信，必须留告警，否则会拿一个无意义的数字去给"通过"。
if [ "$AGE" -lt -60 ] 2>/dev/null; then
	warn="$warn ｜ 末次运行时间晚于本机时钟 $((-AGE)) 分钟，新鲜度不可信"
fi
TREND_N=$(printf '%s' "$TREND" | awk '{print $1+0}')
printf '%s' "$TREND" | awk -v t="$TH_DEGRADE" '
	NR==1 && $2 >= 20 && $3 >= 20 && $6+0 > t+0 { exit 1 }
	{ exit 0 }' || fail="$fail ｜ 耗时退化超过 $TH_DEGRADE%（样本 $TREND_N）"
if [ "$TREND_N" -gt 0 ] && { [ "$(printf '%s' "$TREND" | awk '{print $2+0}')" -lt 20 ] || [ "$(printf '%s' "$TREND" | awk '{print $3+0}')" -lt 20 ]; }; then
	warn="$warn ｜ 耗时趋势半段样本不足 20 次，只作参考、不参与判决"
fi
[ "$GAP_TOTAL" != 0 ] && warn="$warn ｜ 缺口 $GAP_TOTAL 处（确认是漏跑还是计划内停止，登记进 $GAPS_SHOW 后不再计入）"
[ "$TORN_FILES" != 0 ] && warn="$warn ｜ 有 $TORN_FILES 个报告文件尾部不完整（可能正在写入）"
[ "$TALLY_ONLY" != 0 ] && warn="$warn ｜ 台账有 $TALLY_ONLY 条运行没有对应报告（值得查）"
[ "$BADFIELD" != 0 ] && warn="$warn ｜ 有 $BADFIELD 条记录缺 startedAt"

if [ -n "$fail" ]; then
	printf '  ❌ 不通过：%s\n' "${fail# ｜ }"
elif [ -n "$warn" ]; then
	printf '  ⚠ 通过（有告警）：%s\n' "${warn# ｜ }"
else
	printf '  ✅ 通过\n'
fi
printf '  判据　成功率 %s%% ≥ %s%%　｜　危险失败 %s = 0　｜　跳过率 %s%% < %s%%　｜　新鲜度 %s 分钟 ≤ %s\n' \
	"$RATE" "$TH_SUCCESS" "$DANG" "$SKIPRATE" "$TH_SKIP" "$AGE" "$TH_FRESH_MIN"

if [ "$LIST" = 1 ]; then
	sec "逐次运行"
	printf '  %-20s %-4s %-9s %-7s %-8s %s\n' "time(本地)" "dir" "outcome" "nodes" "elapsed" "path / to"
	sort -k1,1n "$TMP/runs2.tsv" | awk -F'\t' '
		$14 == "1" { next }        # 预演不进逐次运行表（表头下方已注明排除了几次）
		{
			code = ($5 == 0 ? "ok" : ($5 == 1 ? "FAILED" : ($5 == 2 ? "usage" : ($5 == 3 ? "skipped" : "?"))))
			printf "  %-20s %-4s %-9s %-7s %-8s %s / %s%s\n", $3, $4, code, $7 "/" $6,
				sprintf("%.1fs", $10/1000), $15, $11,
				($13 != "" && $13 != "0.4.0" ? "  [v" $13 "]" : "")
		}'
fi
printf '\n'
