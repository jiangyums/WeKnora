#!/usr/bin/env bash
# =============================================================================
# weknora-ctl.sh —— WeKnora 原生栈按需启停 v3（systemd app + nginx + 依赖容器）
# 入库位置：scripts/ops/weknora-ctl.sh（222 原生部署专用；模型路径按本机调整）
#
# 原生栈（222 实际运行）：
#   app      systemd weknora-app.service（/root/weknora-native/app/WeKnora，:8081）
#   frontend 原生 nginx.service（:80，/var/www/weknora-ui）
#   依赖容器 docker compose（profile neo4j）：postgres / redis / neo4j(NEO4J_ENABLE=true)
#                              docreader（解析）/ tei-bge / tei-rerank（chat）
#   模型     大模型 systemd qwen4.service（atx-4.6bpw）↔ 小模型 IQ3（nohup，:8080 alias small）
#
# 用法:
#   weknora-ctl.sh up [core|chat|parse|all]   # 停大模型→起 IQ3(small,200K,关思考)→必需组件；场景附加
#   weknora-ctl.sh down                      # 停 weknora-app/nginx/全部容器 → 退 IQ3 → 恢复大模型
#   weknora-ctl.sh big                       # 手动恢复大模型（快照参数）
#   weknora-ctl.sh llama                     # 只重启小模型（服务/容器不动）
#   weknora-ctl.sh graph on|off              # 切 NEO4J_ENABLE（app.env，需重启 app）
#   weknora-ctl.sh status
#   weknora-ctl.sh snapshot                  # 快照当前大模型参数
# =============================================================================
set -u

COMPOSE_DIR=/root/WeKnora
NATIVE_DIR=/root/weknora-native
APP_UNIT=weknora-app.service
NGINX_UNIT=nginx.service
APP_ENV="$NATIVE_DIR/app.env"
LLAMA_BIN=/home/jiang/llamAmpere/llama-server
LLAMA_PORT=8080
# 小模型上下文：200K。256K 在 RTX 3090（24G）上加载后只剩 ~4.6G 余量，
# prefill 的 4096 行 ubatch 会被迫降到 2048（需 ~5.1G scratch）。200K 实测
# 空闲显存约 +0.7G（QSA/SJ-KVaRN 稀疏 KV，非线性于 ctx），关键收益是
# ubatch 回到 4096：长 prompt 预填充不再被腰斩。
SMALL_CTX=204800
# --ple 指向同一模型的第二个分片（IQ3 首片 + UD-Q4_K_XL 次片）。
# draft 无需显式参数：llama-server 会按模型元数据自动启用 Qwen4 DFlash2。
SMALL_PLE=/home/jiang/models/qwen4-gsq-iq3s/Qwen4-35B-A3B-UD-Q4_K_XL-00002-of-00002.gguf
SMALL_LOG=/root/llama_small.log
BIG_LOG=/root/llama_server.log
BIG_ARGS=/root/llama-big.args
T_WAIT=420

START_TS=$(date +%s)
STEP_NO=0
STEP_TOTAL=0
IS_TTY=1; [ -t 1 ] || IS_TTY=0

log(){ echo "[ctl] $*"; }
die(){ printf '\n' >&2; echo "[ctl][失败] $*" >&2; exit 1; }
dc(){ ( cd "$COMPOSE_DIR" && docker compose --profile neo4j "$@" ); }
envv(){ grep -E "^$1=" "$APP_ENV" 2>/dev/null | tail -1 | cut -d= -f2-; }
graph_on(){ [ "$(envv NEO4J_ENABLE)" = "true" ]; }

fmt_dur(){ local s=$1; printf '%d分%02d秒' $((s/60)) $((s%60)); }
gone(){ echo $(( $(date +%s) - START_TS )); }

step(){
  STEP_NO=$((STEP_NO+1))
  printf '\n'
  echo "───── [$STEP_NO/$STEP_TOTAL] $(date +%H:%M:%S) $*"
}

spin(){
  local s=$1 msg=$2
  msg=${msg//$'\r'/}; msg=${msg//$'\n'/ }; msg=${msg:0:64}
  if [ "$IS_TTY" = 1 ]; then
    printf '\r  ⏳ %4ds  %s\033[K' "$s" "$msg"
  elif [ $((s % 30)) -lt 3 ]; then
    echo "  ⏳ ${s}s  $msg"
  fi
}
w_ok(){ printf '\r  ✅ 就绪（用时 %s）\033[K\n' "$(fmt_dur "$1")"; }
w_fail(){ printf '\r  ❌ 未就绪（已等待 %s）\033[K\n' "$(fmt_dur "$1")"; }

wait_http(){                            # wait_http <url> <超时秒>
  local url=$1 t=${2:-240} i code
  for i in $(seq 1 $((t/3))); do
    code=$(curl -s -o /dev/null -w '%{http_code}' "$url" 2>/dev/null || echo 000)
    if [ "$code" = "200" ]; then w_ok $((i*3)); return 0; fi
    spin $((i*3)) "HTTP $code ← $url"
    sleep 3
  done
  w_fail $t; return 1
}

wait_container(){                        # wait_container <名> <超时秒>
  local n=$1 t=${2:-240} i st
  for i in $(seq 1 $((t/3))); do
    st=$(docker inspect -f '{{.State.Health.Status}}' "$n" 2>/dev/null || echo missing)
    if [ "$st" = "healthy" ]; then w_ok $((i*3)); return 0; fi
    spin $((i*3)) "$n health=$st"
    sleep 3
  done
  w_fail $t; return 1
}

# ---------------- llama（模型栈不变） ----------------
llama_stop_all(){
  systemctl stop qwen4.service qwen4-small.service 2>/dev/null
  pkill -f llama-server 2>/dev/null
  local i
  for i in $(seq 1 15); do pgrep -f llama-server >/dev/null 2>&1 || return 0; sleep 1; done
  pkill -9 -f llama-server 2>/dev/null
  sleep 2
}

llama_is_big(){
  local cl
  cl=$(tr '\0' ' ' < "/proc/$(pgrep -f llama-server | head -1)/cmdline" 2>/dev/null)
  case "$cl" in *atx-4.6bpw*) return 0 ;; *) return 1 ;; esac
}

find_small_model(){
  local f real
  for f in $(find /home/jiang/models -maxdepth 2 -iname '*iq3*.gguf' 2>/dev/null); do
    real=$(readlink -f "$f" 2>/dev/null || echo "$f")
    echo "$real" | grep -qi 'iq3' || continue
    case "$real" in
      *-00001-of-*)     echo "$real"; return 0 ;;
      *-0000[2-9]-of-*) continue ;;
      *)                echo "$real"; return 0 ;;
    esac
  done
  return 1
}

llama_start_small(){
  local m; m=$(find_small_model) \
    || die "没找到可用的 IQ3 模型分片（-00001-of-00002）。请先下载完整。"
  : > "$SMALL_LOG"
  log "小模型 = $m"
  # --reasoning off 全局关思考；control-vector nht 双保险（旧脚本仅 cvec）
  # draft（Qwen4 DFlash2）由模型元数据自动启用；--spec-draft-n-max 限验证宽度。
  nohup "$LLAMA_BIN" -m "$m" \
    --ple "$SMALL_PLE" \
    --host 0.0.0.0 --port "$LLAMA_PORT" --alias small \
    -ngl 99 -np 1 -c "$SMALL_CTX" -fa on \
    -ctk sjkvarn4 -ctv sjkvarn4 --spec-draft-n-max 2 --jinja --metrics \
    --reasoning off \
    --control-vector-scaled /home/jiang/models/qwen4-gsq-uncensored/qwen4-35b-a3b-cvec-nht.gguf:1.0 \
    --control-vector-layer-range 1 39 \
    > "$SMALL_LOG" 2>&1 &
}

llama_start_big(){
  if [ -s "$BIG_ARGS" ]; then
    log "用快照参数恢复大模型"
    # shellcheck disable=SC2046
    nohup "$LLAMA_BIN" $(cat "$BIG_ARGS") > "$BIG_LOG" 2>&1 &
  else
    log "无快照，用 systemd 单元恢复大模型"
    systemctl start qwen4.service
  fi
}

wait_llama(){
  local t=${1:-$T_WAIT} src=${2:-$SMALL_LOG} i msg
  for i in $(seq 1 $((t/3))); do
    if curl -sf "http://127.0.0.1:$LLAMA_PORT/health" >/dev/null 2>&1 \
       && curl -s "http://127.0.0.1:$LLAMA_PORT/v1/models" 2>/dev/null | grep -q '"small"'; then
      w_ok $((i*3)); return 0
    fi
    if [ "$src" = "journal" ]; then
      msg=$(journalctl -u qwen4.service -n 1 -o cat 2>/dev/null | cut -c1-90)
    else
      msg=$(tail -n 1 "$src" 2>/dev/null | cut -c1-90)
    fi
    [ -z "$msg" ] && msg="等待 llama-server 监听"
    spin $((i*3)) "$msg"
    sleep 3
  done
  w_fail $t; return 1
}

# ---------------- 原生栈 ----------------
up_core(){
  step "postgres + redis 容器"
  dc up -d postgres redis >/dev/null
  wait_container WeKnora-postgres 180 || die "postgres 未就绪"
  if graph_on; then
    step "neo4j 容器（NEO4J_ENABLE=true，app 引导硬依赖）"
    dc up -d neo4j >/dev/null
    wait_container WeKnora-neo4j 300 || die "neo4j 未就绪"
  else
    step "neo4j —— 跳过（NEO4J_ENABLE != true）"
  fi
  step "weknora-app（systemd，:8081）"
  systemctl start "$APP_UNIT"
  wait_http "http://127.0.0.1:8081/health" 240 || die "weknora-app 未就绪"
  step "nginx（:80）"
  systemctl start "$NGINX_UNIT"
  sleep 2
  curl -sf -o /dev/null http://127.0.0.1/ && w_ok 2 || log "警告: nginx 根路径未返回 200（前端目录缺失不影响后端）"
}

up_parse(){
  step "docreader 容器（仅解析时需要）"
  dc up -d docreader >/dev/null
  wait_container WeKnora-docreader 240 || die "docreader 未就绪"
}

up_chat(){
  step "TEI embedding + rerank"
  docker start tei-bge tei-rerank >/dev/null 2>&1 || true
  wait_http "http://127.0.0.1:8180/health" 240 || die "TEI embedding 未就绪"
  if ! wait_http "http://127.0.0.1:8181/health" 900; then
    log "警告: tei-rerank 预热未完成（CPU 冷启动 10-30 分钟），重排暂不可用；稍后重跑 up chat 补检"
  fi
}

down_all(){
  step "停 weknora-app（systemd）"
  systemctl stop "$APP_UNIT"
  step "停 nginx"
  systemctl stop "$NGINX_UNIT"
  step "停 docreader / TEI"
  dc stop docreader >/dev/null 2>&1
  docker stop tei-bge tei-rerank >/dev/null 2>&1
  step "停 neo4j / postgres / redis"
  dc stop neo4j postgres redis >/dev/null 2>&1
  if pgrep -f llama-server >/dev/null 2>&1 && llama_is_big; then
    step "大模型已在运行 —— 无需切换"
  else
    step "退小模型"
    llama_stop_all
    step "恢复大模型（systemctl start qwen4.service）"
    systemctl start qwen4.service
    wait_llama $T_WAIT journal || die "大模型未就绪，查 journalctl -u qwen4"
  fi
  finish
}

cmd_status(){
  echo "== 原生服务 =="
  systemctl is-active "$APP_UNIT" "$NGINX_UNIT" 2>/dev/null
  echo "== 容器 =="
  docker ps -a --format '{{.Names}} | {{.Status}}' | grep -iE 'weknora|tei' || echo "(无)"
  echo "== llama =="
  pgrep -af llama-server | cut -c1-140 || echo "(未运行)"
  echo "== 端口 =="
  ss -ltn 2>/dev/null | grep -E ':8080|:8081|:8180|:8181' || echo "(无)"
  echo "== NEO4J_ENABLE = $(envv NEO4J_ENABLE || echo 未设置)"
}

finish(){ echo; log "全部完成 ✅  总用时 $(fmt_dur $(gone))"; }

case "${1:-}" in
  up)
    case "${2:-core}" in
      core)  STEP_TOTAL=6 ;;
      chat)  STEP_TOTAL=7 ;;
      parse) STEP_TOTAL=7 ;;
      all)   STEP_TOTAL=8 ;;
      *) die "用法: up [core|chat|parse|all]" ;;
    esac
    log "开始启动 WeKnora 原生栈（场景: ${2:-core}）"
    step "停大模型（systemctl stop qwen4）"
    llama_stop_all
    step "启动小模型 IQ3（ctx=$SMALL_CTX, 别名 small, 端口 $LLAMA_PORT, reasoning off）"
    llama_start_small
    wait_llama || die "小模型未就绪，查 $SMALL_LOG"
    up_core
    case "${2:-core}" in
      chat)  up_chat ;;
      parse) up_parse ;;
      all)   up_parse; up_chat ;;
    esac
    finish
    ;;
  down)
    STEP_TOTAL=6
    log "开始退出 WeKnora"
    down_all
    ;;
  big)
    STEP_TOTAL=2
    step "停当前 llama"; llama_stop_all
    step "恢复大模型"; llama_start_big; wait_llama || die "大模型未就绪"
    finish
    ;;
  llama)
    STEP_TOTAL=2
    step "停当前 llama"; llama_stop_all
    step "启动小模型 IQ3"; llama_start_small; wait_llama || die "小模型未就绪，查 $SMALL_LOG"
    finish
    ;;
  graph)
    case "${2:-}" in
      on)  sed -i -E 's/^NEO4J_ENABLE=.*/NEO4J_ENABLE=true/'  "$APP_ENV" ;;
      off) sed -i -E 's/^NEO4J_ENABLE=.*/NEO4J_ENABLE=false/' "$APP_ENV" ;;
      *) die "用法: graph on|off" ;;
    esac
    log "NEO4J_ENABLE=$(envv NEO4J_ENABLE)"
    systemctl restart "$APP_UNIT"
    wait_http "http://127.0.0.1:8081/health" 240 || die "app 重启后未就绪"
    ;;
  status) cmd_status ;;
  snapshot)
    ps -eo args | grep '[l]lama-server' | head -1 | sed "s|^$LLAMA_BIN ||" > "$BIG_ARGS"
    log "大模型参数已快照到 $BIG_ARGS"
    ;;
  *)
    die "用法: weknora-ctl.sh {up [core|chat|parse|all] | down | big | llama | graph on|off | status | snapshot}" ;;
esac
