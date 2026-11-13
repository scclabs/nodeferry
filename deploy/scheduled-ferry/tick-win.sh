#!/bin/sh
# 定时摆渡（按时间窗收敛）：工作日 07:00–20:00 GPU 节点在 maas，其余时间在 mlops。
#
# 与 tick-a.sh / tick-b.sh 的唯一区别：方向不写死——每格按"当前时刻 + 节假日日历"算出来，
# 于是 crontab 只需要两个触发点（07:00、20:00），周末与法定假日交给日历判定。
#
# 稳的根基：节点已在期望集群时，move 只做验收（纯只读），所以同一方向重复跑无害；
# 失败、半批、手工补跑都不会把事情弄坏。
#
# 与 tick-a.sh / tick-b.sh 的关系：骨架一致（锁、产物、台账、退出码、免密约定），只把方向改成算出来的。
# 上线记录与首次边界核对写在仓库 deploy/scheduled-ferry/README.md —— 本文件不记时间线，免得过期。
#
# 日历格式：<YYYY-MM-DD> <holiday|workday> [原因]，只写与星期不一致的日子；
#   还必须有一行 "# 覆盖至 YYYY-MM-DD" 声明有效期：过期即拒搬，不会静默退化成"只看星期"。
# 模板见仓库 deploy/scheduled-ferry/calendar.example.tsv，落盘为 /root/.nodeferry/calendar.tsv。
#
# 产物（都在 /root/.nodeferry/logs/）：
#   tally.tsv            一行一次运行（12 列）；**统计以报告流为准**，台账用于交叉校验
#   A-<日期>.log/.jsonl  maas→mlops 当天的人读日志与报告流
#   B-<日期>.log/.jsonl  mlops→maas 当天的人读日志与报告流
#   errors.log           日历/清单/二进制缺失这类"没跑起来"的原因
set -u

# ---------- 可调参数 ----------
ROOT=/root/.nodeferry
WORK_CLUSTER=maas           # 工作日工作时段待在哪个集群
OFF_CLUSTER=mlops           # 其余时间待在哪个集群
WIN_START=420               # 工作时段起点 07:00 = 7*60
WIN_END=1200                # 工作时段终点 20:00 = 20*60（不含）
# 窗口边界与 crontab 的触发点必须成对改：窗口定义"什么时候该在哪"，crontab 决定"什么时候去看一眼"。
# 只改一边的后果是静默退化（触发点落在窗口外 / 错过边界），所以两处写在同一段文档里。
TZ_EXPECT=${TZ_EXPECT:-+0800}  # 本机时区必须等于它（窗口按本地时间算）；不符即拒搬
CAL=$ROOT/calendar.tsv      # 节假日/调休日历
HOLD=$ROOT/hold             # 存在即冻结搬运（保持现状），用于临时封禁
DRY_RUN=${DRY_RUN:-0}       # 1 = 只跑 --plan，零副作用（预演用）
NOTIFY_CMD=${NOTIFY_CMD:-}  # 预留通知接口：真有台被搬动时调用 <A|B> <退出码>；空 = 不调用
# 批量并发度：0.6.0 起 `--nodes` 路径默认取 `move.concurrency`（默认 4），也就是"最多 4 台同时进
# 不可逆窗口"。ferry 只有 3 台、`→ maas` 还带 `--force`，所以这里**显式钉 1**（一次一台），保持
# "爆炸半径 1 台"。要提速就在 crontab 的环境里显式给 CONCURRENCY，别让它跟着工具默认值漂移。
CONCURRENCY=${CONCURRENCY:-1}
# 并发度上限：必须与工具的 config.MaxConcurrency 保持一致（internal/config/config.go）。
# 脚本拦一道只是为了"早报错"——坏值会让每一格都拒搬，等到日志里才发现就晚了。
# 【维护】工具上限变动时这里要同步改，否则脚本会比工具更早拒绝。
CONCURRENCY_MAX=100

# cron 的环境是空的：没有 PATH、没有 SSH_AUTH_SOCK。
# 免密靠无口令密钥 + ~/.ssh/config 里的 IdentityFile，不能靠 ssh-agent。
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH

# 文件描述符上限：cron 继承 systemd 的 DefaultLimitNOFILESoft=1024，而高并发搬运时
# 每个并发 SSH 在父进程占约 3 个管道 fd（stdout/stderr/stdin），加上 HTTPS 连接与日志，
# 1024 在几十并发时就会撞到。硬限是 1048576，所以这里直接抬到 65535。
ulimit -n 65535 2>/dev/null || echo "WARN: ulimit -n 65535 失败，当前 $(ulimit -n)" >&2

NODEFERRY=$ROOT/bin/nodeferry
LOGS=$ROOT/logs
TALLY=$LOGS/tally.tsv
DAY=$(date +%Y-%m-%d)
TS=$(date +%Y-%m-%dT%H:%M:%S)

mkdir -p "$LOGS" || exit 1

# ---------- 启动前的硬检查：任一不过就拒搬（fail closed：写 errors.log 并通知）----------
# 判定前的失败没有方向可报，通知的第一个参数传 "-"；正常运行在末尾按"真搬动或退出码非 0"调用。
fail() {   # fail <方向|-> <退出码> <说明>
  echo "$TS 任务 ${1}：$3" >> "$LOGS/errors.log"
  if [ -n "$NOTIFY_CMD" ]; then $NOTIFY_CMD "$1" "$2" >> "$LOGS/errors.log" 2>&1 || :; fi
  exit "$2"
}

# 时区自检：窗口判定吃的是本机时间，时区不对整张时间表就整体偏移（执行机曾在 UTC 上，差 8 小时）。
if [ -n "$TZ_EXPECT" ] && [ "$(date +%z)" != "$TZ_EXPECT" ]; then
  fail - 1 "本机时区是 $(date +%z)（要求 $TZ_EXPECT），本格不搬——时间表会整体偏移"
fi

# 并发度自检：坏值会让每一格都拒搬，所以要早报错（工具本身对越界值也退 2）。
case "$CONCURRENCY" in
  ''|*[!0-9]*) fail - 2 "CONCURRENCY=${CONCURRENCY} 不是正整数（工具允许 1-${CONCURRENCY_MAX}），本格不搬" ;;
esac
if [ "$CONCURRENCY" -lt 1 ] || [ "$CONCURRENCY" -gt "$CONCURRENCY_MAX" ]; then
  fail - 2 "CONCURRENCY=$CONCURRENCY 超出工具允许的 1-${CONCURRENCY_MAX}，本格不搬"
fi

if [ ! -s "$CAL" ]; then
  fail - 1 "日历 $CAL 不存在或为空，本格不搬"
fi

# 逐行校验：日期必须 YYYY-MM-DD、标记只认 workday/holiday、同一天不能出现两次。
calerr=$(awk '
  $1 ~ /^#/ { next }
  !NF      { next }
  {
    if ($1 !~ /^[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]$/) { print NR " 行日期格式不对（要 YYYY-MM-DD）：" $1; exit }
    if ($2 != "workday" && $2 != "holiday")                      { print NR " 行标记不对（只认 workday/holiday）：" $2; exit }
    if ($1 in seen)                                              { print NR " 行与第 " seen[$1] " 行重复：" $1; exit }
    seen[$1] = NR
  }' "$CAL")
[ -n "$calerr" ] && fail - 1 "日历 $CAL 第 $calerr，本格不搬"

# 有效期：必须显式声明覆盖到哪天。过期就拒搬，而不是静默按星期判定——
# 2027 年安排没补进来时，元旦会被当成普通工作日搬去 maas。
caluntil=$(awk '$1 == "#" && $2 == "覆盖至" { d = $3 } END { print d }' "$CAL")
case "$caluntil" in
  [0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]) ;;
  *) fail - 1 "日历 $CAL 的 '# 覆盖至' 必须是 YYYY-MM-DD（当前：${caluntil:-缺}），本格不搬" ;;
esac
if awk -v d="$DAY" -v u="$caluntil" 'BEGIN { exit !(d > u) }'; then
  fail - 1 "日历 $CAL 只覆盖到 $caluntil，今天 $DAY 已超出，本格不搬——请补下一年度安排并推后这一行"
fi

# ---------- 判定：期望集群 DESIRED / 源集群 SOURCE ----------
h=$(date +%H); h=${h#0}; [ -z "$h" ] && h=0     # 边界是整点，小时粒度就够
now=$((h * 60))

workday=0
if awk -v d="$DAY" '$1 == d && $2 == "workday" {f=1} END {exit !f}' "$CAL"; then
  workday=1                                     # 调休补班的周六/周日
elif awk -v d="$DAY" '$1 == d && $2 == "holiday" {f=1} END {exit !f}' "$CAL"; then
  workday=0                                     # 法定假日、调休放假日
else
  dow=$(date +%u); [ "$dow" -le 5 ] && workday=1
fi

# DIR 沿用实测脚本的约定：A = maas→mlops，B = mlops→maas（这样 summarize.sh 直接可用）
if [ "$workday" = 1 ] && [ "$now" -ge "$WIN_START" ] && [ "$now" -lt "$WIN_END" ]; then
  DESIRED=$WORK_CLUSTER; SOURCE=$OFF_CLUSTER; DIR=B
else
  DESIRED=$OFF_CLUSTER;  SOURCE=$WORK_CLUSTER; DIR=A
fi

LOG=$LOGS/$DIR-$DAY.log
JSONL=$LOGS/$DIR-$DAY.jsonl
REPORT=$LOGS/.last-$DIR.json

if [ ! -s "$ROOT/nodes.txt" ]; then
  fail "$DIR" 2 "节点清单 $ROOT/nodes.txt 不存在或为空，未执行"
fi
if [ ! -x "$NODEFERRY" ]; then
  fail "$DIR" 2 "$NODEFERRY 不存在或不可执行，未执行"
fi

if [ -e "$HOLD" ]; then
  echo "===== $TS 任务 ${DIR}：hold 生效（$(head -n1 "$HOLD" 2>/dev/null)），本格不搬 =====" >> "$LOG"
  # 冻结也要在台账留一行：否则统计上表现为"缺口"，看不出是人为冻结。
  printf '%s\t%s\t%s\t-\t-\t-\t-\t-\t-\thold 冻结（本格未搬）\t-\t-\n' "$TS" "$DIR" 0 >> "$TALLY"
  exit 0
fi

# ---------- 执令 ----------
# 不对称强搬：只有 mlops→maas 加 --force（放行源集群上的非 DaemonSet 负载，会让这些 Pod 中断）；
# maas→mlops 一律不加，门禁不过就留到下一个触发点，绝不打断 maas 上的作业。
set -- --nodes "$ROOT/nodes.txt" --from "$SOURCE" --to "$DESIRED" \
       --lock "$ROOT/lock" --config "$ROOT/config.yaml" --report "$REPORT" \
       --concurrency "$CONCURRENCY"
[ "$DESIRED" = "$WORK_CLUSTER" ] && set -- "$@" --force
MODE=""
[ "$DRY_RUN" = 1 ] && { set -- "$@" --plan; MODE="（dry-run）"; }

echo "===== $TS 任务 ${DIR}：$SOURCE → $DESIRED$MODE =====" >> "$LOG"
# 记下真正执行的那条命令：边界核对时最想知道的就是"这次带没带 --force"（--force 只出现在
# 期望 maas 的方向上）。不记的话日志里翻不出来，只能靠读代码推断。
echo "执令：$NODEFERRY move $*" >> "$LOG"
"$NODEFERRY" move "$@" >> "$LOG" 2>&1
CODE=$?
echo "退出码=$CODE" >> "$LOG"

# 报告流：按天追加
# 报告流与台账只在真跑时写：预演不该污染统计口径（否则台账里会多出一行"看着像真跑、
# 实际 ok=0 / planned"的记录，且与真实运行难以区分）。
if [ "$DRY_RUN" = 1 ]; then
  echo "（dry-run：按预演约定不写报告流与台账，判定与逐台结果见本日志）" >> "$LOG"
else
  # 报告流：按天追加
  [ -s "$REPORT" ] && cat "$REPORT" >> "$JSONL"

  # 台账：一行一次运行（12 列，列序见仓库 deploy/scheduled-ferry/README.md）
  if [ -s "$REPORT" ]; then
    jq -r --arg ts "$TS" --arg dir "$DIR" --argjson code "$CODE" '
      [ $ts, $dir, $code,
        (.summary.total // 0), (.summary.ok // 0), (.summary.failed // 0), (.summary.skipped // 0),
        (.summary.elapsedMs // 0),
        ([.items[]? | select(.outcome == "failed") | (.failedAt // "?")] | first // ""),
        ([.items[]? | select(.outcome == "failed") | (.error // "")] | first // "" | gsub("\t"; " ") | .[0:80]),
        ([.items[]? | select(.outcome == "failed" and .migrationDone == true)] | length),
        ([.items[]? | "\(.node):\(.outcome)/\(.path // "-")"] | join(" "))
      ] | @tsv' "$REPORT" >> "$TALLY" 2>/dev/null || \
      printf '%s\t%s\t%s\t?\t?\t?\t?\t?\t?\t台账解析失败\t?\t?\n' "$TS" "$DIR" "$CODE" >> "$TALLY"
  else
    printf '%s\t%s\t%s\t-\t-\t-\t-\t-\t-\t无报告文件\t-\t-\n' "$TS" "$DIR" "$CODE" >> "$TALLY"
  fi
fi

# 通知：真有台被搬动（path=source/no-source）算一次切换；**退出码非 0（失败/未执行）也要叫人**——
# 门禁拒绝、时区不符这类失败一个节点都不会动，只靠"搬动才通知"就等于没有告警。预演不通知。
# $NOTIFY_CMD 故意不加引号：允许写成 "sh /path/notify.sh" 这种带参数的形式。
if [ "$DRY_RUN" != 1 ] && [ -n "$NOTIFY_CMD" ]; then
  moved=0
  if [ -s "$REPORT" ]; then
    moved=$(jq -r '[.items[]? | select(.path == "source" or .path == "no-source")] | length' "$REPORT" 2>/dev/null || echo 0)
  fi
  if [ "${moved:-0}" -gt 0 ] || [ "$CODE" -ne 0 ]; then
    $NOTIFY_CMD "$DIR" "$CODE" >> "$LOG" 2>&1 || :
  fi
fi

exit "$CODE"
