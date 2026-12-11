#!/bin/sh
# pool14_rss.sh PID FILE
# Write the resident set size of PID (KB) to FILE every 30 s while it runs.
while kill -0 "$1" 2>/dev/null; do
  echo "$(date '+%F %T') $(ps -o rss= -p "$1" | tr -d ' ')"
  sleep 30
done >> "$2"
