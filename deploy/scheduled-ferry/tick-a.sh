#!/bin/sh
# 定时摆渡任务 A：集群 A → 集群 B。
#
# 方案、通过判据与止损线见 docs/scheduled-ferry-test.md；
# 本机文件布局（配置/日志/脚本/二进制都在 /root/.nodeferry 下）见该目录的 README.md。
#
# 为什么要这层脚本：cron 自己不留退出码，也表达不了"没执行(3)"与"失败(1)"的区别，
# 而这两件事在统计上必须分开。脚本把退出码与逐台结果写成一行台账，评审只读一个文件。
#
# 产物（都在 /root/.nodeferry/logs/）：
#   tally.tsv        一行一次运行 —— 统计只看这个文件
#   A-<日期>.log     当天的人读日志（一个任务一天一个文件，不按次堆积）
#   A-<日期>.jsonl   当天的报告流（追加，jq -s 可聚合，用于逐台细节）
set -u

# 集群短名必须与 config.yaml 里的 name 一致
FROM=maas
TO=mlops
DIR=A

# cron 的环境是空的：没有 PATH、没有 SSH_AUTH_SOCK。
# 免密靠无口令密钥 + ~/.ssh/config 里的 IdentityFile，不能靠 ssh-agent。
PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export PATH

ROOT=/root/.nodeferry
NODEFERRY=$ROOT/bin/nodeferry
LOGS=$ROOT/logs
TALLY=$LOGS/tally.tsv
DAY=$(date +%Y-%m-%d)
LOG=$LOGS/$DIR-$DAY.log
JSONL=$LOGS/$DIR-$DAY.jsonl
REPORT=$LOGS/.last-$DIR.json
TS=$(date +%Y-%m-%dT%H:%M:%S)

mkdir -p "$LOGS" || exit 1
if [ ! -s "$ROOT/nodes.txt" ]; then
  echo "$TS 任务 ${DIR}：节点清单 $ROOT/nodes.txt 不存在或为空，未执行" >> "$LOGS/errors.log"
  exit 2
fi
if [ ! -x "$NODEFERRY" ]; then
  echo "$TS 任务 ${DIR}：$NODEFERRY 不存在或不可执行，未执行" >> "$LOGS/errors.log"
  exit 2
fi

echo "===== $TS 任务 ${DIR}：$FROM → $TO =====" >> "$LOG"

"$NODEFERRY" move \
  --nodes "$ROOT/nodes.txt" \
  --from "$FROM" --to "$TO" \
  --lock "$ROOT/lock" \
  --config "$ROOT/config.yaml" \
  --report "$REPORT" >> "$LOG" 2>&1
CODE=$?
echo "退出码=$CODE" >> "$LOG"

# 报告流：按天追加
[ -s "$REPORT" ] && cat "$REPORT" >> "$JSONL"

# 台账：一行一次运行。列序见 /root/.nodeferry/README.md。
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

exit "$CODE"
