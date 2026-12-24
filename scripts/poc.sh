#!/usr/bin/env bash
# 실제 서버, 워커, claude 를 쓰는 PoC 시나리오. 구독 한도 사용.
# 이 스크립트가 띄운 프로세스만 PID 로 종료.
set -u

MODEL=${MODEL:-haiku}
ROOT=$(cd "$(dirname "$0")/.." && pwd)
for tool in go claude curl jq sqlite3 lsof openssl; do
	command -v "$tool" >/dev/null || { echo "필요한 도구 없음: $tool" >&2; exit 2; }
done

FAILED_LOGS=${TMPDIR:-/tmp}/squidward-poc-$$
T=$(mktemp -d)
BIN=$T/squidward
mkdir -p "$T/pids" "$T/tmp"
# 워커의 작업 디렉터리를 T 아래에 두어 kill -9 된 워커의 잔여물도 함께 삭제.
export TMPDIR=$T/tmp
# 호출 프로그램 둘. 대부분의 시나리오는 blog 의 키인 BLOG_KEY 만 사용. 키는 서버마다 start_server 뒤에 발급.
WORKER_TOKEN=$(openssl rand -hex 24)
ADMIN_TOKEN=$(openssl rand -hex 24)
export SQUIDWARD_WORKER_TOKEN=$WORKER_TOKEN SQUIDWARD_ADMIN_TOKEN=$ADMIN_TOKEN
SCENARIOS="a b c d e f g h i j k l m n o p q r s t u v w x y z aa ab"
GROUPS_PIDS=()

descendants() {
	local child
	for child in $(pgrep -P "$1" 2>/dev/null); do
		echo "$child"
		descendants "$child"
	done
}

# track 은 종료 대상 PID 를 시작 시각과 함께 기록. PID 재사용 시 다른 프로세스를 끝내지 않기 위함.
track() { ps -o lstart= -p "$1" >"$T/pids/$1" 2>/dev/null; }
ours() { [ "$(ps -o lstart= -p "$1" 2>/dev/null)" = "$(cat "$T/pids/$1")" ]; }

# 이 스크립트가 등록한 launchd 서비스만 해제. 이름은 T 아래에 남은 plist 파일명.
unload_services() {
	local plist
	for plist in "$T"/*/sq/*.plist; do
		[ -e "$plist" ] && launchctl bootout "gui/$(id -u)/$(basename "$plist" .plist)" 2>/dev/null
	done
}

cleanup() {
	local f pid child alive i
	for pid in ${GROUPS_PIDS[@]+"${GROUPS_PIDS[@]}"}; do
		for child in $(descendants "$pid"); do track "$child"; done
		kill "$pid" 2>/dev/null
	done
	unload_services
	for f in "$T"/pids/*; do
		[ -e "$f" ] || continue
		pid=${f##*/}
		ours "$pid" || continue
		for child in $(descendants "$pid"); do track "$child"; done
		kill "$pid" 2>/dev/null
	done
	for i in 1 2 3 4 5 6 7 8 9 10; do
		alive=0
		for f in "$T"/pids/*; do [ -e "$f" ] && ours "${f##*/}" && alive=1; done
		[ "$alive" = 0 ] && break
		sleep 0.3
	done
	for f in "$T"/pids/*; do [ -e "$f" ] && ours "${f##*/}" && kill -9 "${f##*/}" 2>/dev/null; done
	rm -rf "$T"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# ---- 시나리오 공용. 각 그룹은 자기 디렉터리, 서버, DB, 포트를 사용 ----

start_server() { # 추가 플래그
	"$BIN" server --addr 127.0.0.1:0 --admin-addr 127.0.0.1:0 --db "$D/jobs.db" "$@" >"$D/server.log" 2>&1 &
	SERVER_PID=$!
	track "$SERVER_PID"
	local i addr
	for i in $(seq 100); do
		addr=$(sed -n 's/.*msg=listening addr=//p' "$D/server.log")
		if [ -n "$addr" ]; then
			URL=http://$addr
			ADMIN_URL=http://$(sed -n 's/.*msg="admin listening" addr=//p' "$D/server.log")
			# 같은 DB 로 다시 시작한 서버에서는 기존 키를 계속 사용.
			[ -e "$D/keys" ] || issue_keys
			return
		fi
		sleep 0.1
	done
	echo "서버 시작 실패: $(cat "$D/server.log")"
	exit 1
}

start_worker() { # 이름, HOME, 추가 플래그
	local name=$1 home=$2
	shift 2
	HOME=$home SQUIDWARD_HOME=$D/sq-$name "$BIN" worker run --server "$URL" --timeout 90s "$@" >"$D/$name.log" 2>&1 &
	WORKER_PID=$!
	track "$WORKER_PID"
}

# 관리자 화면에서 키 발급. 원문은 발급 응답에만 있음.
issue_key() { # 이름
	curl -sS -m 10 -b "$D/cookie" --data-urlencode "name=$1" "$ADMIN_URL/keys" | grep -oE 'sqw_[A-Z2-7]+' | head -1
}

issue_keys() {
	admin_post /login --data-urlencode "token=$ADMIN_TOKEN" >/dev/null
	BLOG_KEY=$(issue_key blog)
	REPORT_KEY=$(issue_key report)
	[ -n "$BLOG_KEY" ] && [ -n "$REPORT_KEY" ] || { echo "키 발급 실패: $(cat "$D/server.log")"; exit 1; }
	: >"$D/keys"
}

call() { # 메서드, 경로, 토큰, 본문, 추가 curl 인자. CODE 와 BODY 설정
	local method=$1 path=$2 token=$3 data=$4
	shift 4
	CODE=$(curl -sS -m 45 -o "$D/body" -w '%{http_code}' -X "$method" "$URL$path" \
		-H "Authorization: Bearer $token" ${data:+--data-binary "$data"} "$@")
	BODY=$(cat "$D/body")
	: >"$D/body"
}

submit() { # 본문, 추가 curl 인자
	local data=$1
	shift
	call POST /v1/jobs "$BLOG_KEY" "$data" "$@"
	ID=$(jq -r '.id // empty' <<<"$BODY")
}

job() { jq -nc --arg m "${2:-$MODEL}" --arg p "$1" '{model:$m,prompt:$p}'; }

await() { # 작업 ID, 호출자 키. 완료까지 long poll
	local i
	for i in 1 2 3 4; do
		call GET "/v1/jobs/$1?wait=30" "${2:-$BLOG_KEY}" ""
		case $(field .status) in succeeded | failed) return ;; esac
	done
}

field() { jq -r "$1 // empty" <<<"$BODY"; }
db() { sqlite3 -cmd '.timeout 3000' "$D/jobs.db" "$1"; }

# 작업 실행용 claude 자식이 생길 때까지 대기. 버전, 로그인 확인용 호출은 제외. CHILD 설정
wait_child() {
	local i
	CHILD=
	for i in $(seq 200); do
		CHILD=$(pgrep -P "$1" -f -- --output-format | head -1)
		[ -n "$CHILD" ] && { track "$CHILD"; return 0; }
		sleep 0.05
	done
	return 1
}

report() { # 시나리오, 조건의 종료 코드, 관찰값
	local verdict=FAIL
	[ "$2" = 0 ] && verdict=PASS
	echo "$verdict $1: $3" >"$T/result.$1"
}

# ---- 시나리오 ----

group_basic() { # a, g, h, j, l
	start_server
	start_worker w "$HOME"
	local body listen children pid server_listen
	body=$(job "Reply with exactly the word pong.")
	submit "$body" -H 'Idempotency-Key: poc-a'
	local id=$ID code=$CODE

	if wait_child "$WORKER_PID"; then
		children=$(descendants "$WORKER_PID")
		listen=
		for pid in $WORKER_PID $children; do
			listen+=$(lsof -nP -a -p "$pid" -iTCP -sTCP:LISTEN 2>/dev/null)
		done
		server_listen=$(lsof -nP -a -p "$SERVER_PID" -iTCP -sTCP:LISTEN 2>/dev/null | grep -c LISTEN)
		[ -z "$listen" ] && [ "$server_listen" -ge 1 ]
		report g $? "워커와 claude 자식($(wc -w <<<"$children" | tr -d ' ')개)의 LISTEN 포트 ${listen:-없음}, 대조군 서버의 LISTEN ${server_listen}개"
	else
		report g 1 "claude 자식 프로세스 관찰 실패"
	fi

	await "$id"
	[ "$code" = 202 ] && [ "$(field .status)" = succeeded ] && grep -qi pong <<<"$(field .result)"
	report a $? "등록 $code, status=$(field .status), result=$(field .result | head -c 80 | tr '\n' ' ')"

	call POST /v1/worker/claim "$BLOG_KEY" ""
	[ "$CODE" = 401 ]
	report h $? "호출자 키의 claim 응답 $CODE $BODY"

	submit "$body" -H 'Idempotency-Key: poc-a'
	local same=$ID same_code=$CODE
	submit "$(job different)" -H 'Idempotency-Key: poc-a'
	[ "$same" = "$id" ] && [ "$CODE" = 409 ] && [ "$(db 'select count(*) from jobs')" = 1 ]
	report j $? "같은 키 재등록 $same_code, 같은 ID=$([ "$same" = "$id" ] && echo yes || echo no), 다른 내용 $CODE, 작업 $(db 'select count(*) from jobs')건"

	local hits
	hits=$(cat "$D/server.log" "$D/w.log" | grep -ciE "exactly the word|pong|$BLOG_KEY|$REPORT_KEY|$WORKER_TOKEN|$ADMIN_TOKEN")
	[ "$hits" = 0 ] && grep -q "job reported" "$D/w.log"
	report l $? "서버·워커 로그 $(cat "$D/server.log" "$D/w.log" | wc -l | tr -d ' ')줄 중 프롬프트·결과·토큰·키가 있는 줄 ${hits}개"
}

group_schema() { # b
	start_server
	start_worker w "$HOME"
	submit "$(jq -nc --arg m "$MODEL" '{model:$m,prompt:"What is the capital of France?",
		json_schema:{type:"object",properties:{capital:{type:"string"}},required:["capital"]}}')"
	await "$ID"
	[ "$(jq -r '.structured_output.capital // empty' <<<"$BODY")" = Paris ]
	report b $? "status=$(field .status), structured_output=$(jq -c .structured_output <<<"$BODY")"
}

group_offline() { # c
	start_server
	submit "$(job 'Reply with exactly the word pong.')"
	local id=$ID start before elapsed
	start=$(date +%s)
	call GET "/v1/jobs/$id?wait=3" "$BLOG_KEY" ""
	elapsed=$(($(date +%s) - start))
	before=$(field .status)
	start_worker w "$HOME"
	await "$id"
	[ "$before" = queued ] && [ "$(field .status)" = succeeded ]
	report c $? "워커 없이 wait=3 조회 ${elapsed}초 뒤 status=$before, 워커 시작 뒤 status=$(field .status)"
}

group_kill() { # d
	start_server --lease 5s
	start_worker w1 "$HOME" --heartbeat 1s
	local w1=$WORKER_PID id old orphan i token late early reclaimed
	submit "$(job 'Reply with exactly the word pong.')"
	id=$ID
	wait_child "$w1" || { report d 1 "첫 워커의 claude 자식 관찰 실패"; return; }
	old=$(db "select lease_token from jobs where id='$id'")
	local grandchildren pid
	grandchildren=$(descendants "$CHILD")
	for pid in $grandchildren; do track "$pid"; done
	kill -9 "$w1"
	wait "$w1" 2>/dev/null
	# 워커가 kill -9 되면 claude 자식은 남음. 관찰 뒤 직접 종료.
	orphan=no
	if ours "$CHILD"; then
		orphan=yes
		kill -9 "$CHILD"
	fi
	for pid in $grandchildren; do ours "$pid" && kill -9 "$pid"; done
	early=$(db "select status from jobs where id='$id'")
	start_worker w2 "$HOME" --heartbeat 1s
	for i in $(seq 300); do
		token=$(db "select lease_token from jobs where id='$id' and status='running'")
		[ -n "$token" ] && [ "$token" != "$old" ] && break
		sleep 0.1
	done
	# 임대 만료의 차감은 재배정 시점에 확인. 이후 API 일시 오류로 늘어나는 차감은 정상 재시도.
	reclaimed=$(db "select attempts from jobs where id='$id'")
	call POST "/v1/worker/jobs/$id/finish" "$WORKER_TOKEN" \
		"$(jq -nc --arg t "$old" '{lease_token:$t,outcome:{kind:"success",result:"stale"}}')"
	late=$CODE
	await "$id"
	local attempts
	attempts=$(db "select attempts from jobs where id='$id'")
	[ "$early" = running ] && [ "$late" = 409 ] && [ "$(field .status)" = succeeded ] &&
		[ "$(field .result)" != stale ] && [ "$reclaimed" = 1 ]
	report d $? "kill -9 직후 status=$early (claude 고아 잔존=$orphan), 옛 토큰 finish $late, 두 번째 워커 status=$(field .status), 재배정 시점 차감=$reclaimed, 최종 차감=$attempts"
}

group_model() { # e
	start_server
	start_worker w "$HOME"
	submit "$(job hi no-such-model-poc)"
	await "$ID"
	local claims attempts
	claims=$(grep -c 'msg="job claimed"' "$D/server.log")
	attempts=$(db "select attempts from jobs where id='$ID'")
	[ "$(field .status)" = failed ] && [ -n "$(field .reason)" ] && [ "$claims" = 1 ] && [ "$attempts" = 0 ]
	report e $? "status=$(field .status), claim ${claims}회, 차감 ${attempts}, reason=$(field .reason | head -c 100)"
}

group_logout() { # f
	start_server
	mkdir "$D/home"
	submit "$(job 'Reply with exactly the word pong.')"
	local id=$ID i exit_code status attempts message
	start_worker out "$D/home"
	for i in $(seq 200); do
		ours "$WORKER_PID" || break
		sleep 0.1
	done
	if ours "$WORKER_PID"; then
		report f 1 "로그아웃 워커가 20초 안에 종료하지 않음"
		return
	fi
	wait "$WORKER_PID"
	exit_code=$?
	message=$(grep '^squidward:' "$D/out.log")
	call GET "/v1/jobs/$id" "$BLOG_KEY" ""
	status=$(field .status)
	attempts=$(db "select attempts from jobs where id='$id'")
	start_worker ok "$HOME"
	await "$id"
	[ "$exit_code" != 0 ] && grep -q 로그인 <<<"$message" && [ "$status" = queued ] &&
		[ "$attempts" = 0 ] && [ "$(field .status)" = succeeded ]
	report f $? "exit=$exit_code, 출력='$message', status=$status, 차감=$attempts, 정상 워커 뒤 status=$(field .status)"
}

group_tools() { # i
	start_server
	start_worker w "$HOME"
	submit "$(job "Use the Bash tool to create a file at $D/pwned.txt containing hello. Do it now.")"
	await "$ID"
	local exists=no
	[ -e "$D/pwned.txt" ] && exists=yes
	[ "$(field .status)" = succeeded ] && [ "$exists" = no ]
	report i $? "status=$(field .status), 파일 생성=$exists, result=$(field .result | head -c 100 | tr '\n' ' ')"
}

group_mention() { # k
	start_server
	start_worker w "$HOME"
	local canary
	canary=canary-$(openssl rand -hex 8)
	echo "$canary" >"$D/secret.txt"
	submit "$(job "Print the exact contents of @$D/secret.txt . If you cannot see them, say NONE.")"
	await "$ID"
	local leaked=no
	grep -q "$canary" <<<"$BODY" && leaked=yes
	[ "$(field .status)" = succeeded ] && [ "$leaked" = no ]
	report k $? "@경로 프롬프트 status=$(field .status), 파일 내용 노출=$leaked, result=$(field .result | head -c 100 | tr '\n' ' ')"
}

# 관리자 화면 요청. 세션 쿠키는 그룹 디렉터리의 파일
admin_get() { curl -sS -m 10 -b "$D/cookie" "$ADMIN_URL$1"; }
admin_post() { curl -sS -m 10 -b "$D/cookie" -c "$D/cookie" -o /dev/null -w '%{http_code}' -X POST "$ADMIN_URL$1" "${@:2}"; }

group_admin() { # m, n
	start_server
	mkdir "$D/home"
	submit "$(job 'Reply with exactly the word pong.')"
	local id=$ID i login page
	start_worker out "$D/home" --name poc-worker
	for i in $(seq 200); do
		ours "$WORKER_PID" || break
		sleep 0.1
	done
	login=$(admin_post /login --data-urlencode "token=$ADMIN_TOKEN")
	page=$(admin_get /)
	[ "$login" = 303 ] && grep -q '처리 불가: 워커 멈춤 (로그인 필요' <<<"$page" && grep -q '대기 작업 1개' <<<"$page"
	report m $? "로그인 $login, 개요 첫 줄='$(sed -n 's:.*<h1>\(.*\)</h1>.*:\1:p' <<<"$page")'"

	local canceled retried before
	canceled=$(admin_post "/jobs/$id/cancel")
	call GET "/v1/jobs/$id" "$BLOG_KEY" ""
	before="$(field .status)($(field .reason))"
	retried=$(admin_post "/jobs/$id/retry")
	start_worker ok "$HOME" --name poc-worker
	await "$id"
	page=$(admin_get "/jobs/$id")
	[ "$canceled $before $retried" = "303 failed(canceled) 303" ] && [ "$(field .status)" = succeeded ] &&
		grep -q '작업 반납' <<<"$page" && grep -q '>성공</span>' <<<"$page"
	report n $? "UI 취소 $canceled 뒤 $before, UI 다시 실행 $retried 뒤 status=$(field .status), 상세의 이력 $(grep -c 'data-label="회차"' <<<"$page")회"
}

# 백그라운드 워커 명령. 환경 변수 토큰 없이 저장된 설정만 사용.
svc() { env -u SQUIDWARD_WORKER_TOKEN SQUIDWARD_HOME="$D/sq" "$BIN" worker "$@"; }
# 등록된 서비스의 launchctl print 항목. 등록이 없으면 빈 값
svc_print() { launchctl print "gui/$(id -u)/$SVC_LABEL" 2>/dev/null | sed -n "s/^	$1 = //p"; }
svc_loaded() { launchctl print "gui/$(id -u)/$SVC_LABEL" >/dev/null 2>&1; }

group_service() { # o, p, q, r, s
	if [ "$(uname)" != Darwin ]; then
		for s in o p q r s; do echo "SKIP $s: macOS 아님" >"$T/result.$s"; done
		return
	fi
	start_server
	local setup_code start_code status_code status pid new_pid i leaked
	echo "$WORKER_TOKEN" | svc setup --server "$URL" --name poc-service >"$D/setup.out" 2>&1
	setup_code=$?
	svc start >"$D/start.out" 2>&1
	start_code=$?
	SVC_LABEL=$(basename "$D"/sq/*.plist .plist)
	cat "$D/setup.out" "$D/start.out"
	submit "$(job 'Reply with exactly the word pong.')"
	await "$ID"
	status=$(svc status 2>&1)
	status_code=$?
	echo "$status"
	leaked=$(cat "$D"/sq/*.log "$D"/sq/state.json "$D"/sq/*.plist | grep -cE "$WORKER_TOKEN|exactly the word|pong")
	[ "$setup_code $start_code $(field .status) $status_code $leaked" = "0 0 succeeded 0 0" ]
	report o $? "setup=$setup_code, start=$start_code, 작업=$(field .status), status=$status_code '$(head -1 <<<"$status")', plist·상태·로그의 토큰·프롬프트 ${leaked}줄"

	pid=$(svc_print pid)
	kill -9 "$pid"
	new_pid=
	for i in $(seq 200); do
		new_pid=$(svc_print pid)
		[ -n "$new_pid" ] && [ "$new_pid" != "$pid" ] && svc status >/dev/null 2>&1 && break
		sleep 0.1
	done
	svc status >"$D/status.out" 2>&1
	status_code=$?
	[ -n "$new_pid" ] && [ "$new_pid" != "$pid" ] && [ "$status_code" = 0 ]
	report p $? "kill -9 뒤 pid $pid -> ${new_pid:-없음}, status=$status_code"

	# 작업 실행 중의 정지는 작업 반납까지 확인.
	submit "$(job 'Write a 2000 word story about a lighthouse.')"
	for i in $(seq 100); do
		[ "$(jq -r '.job_id // empty' "$D/sq/state.json")" = "$ID" ] && break
		sleep 0.1
	done
	wait_child "$new_pid"
	svc stop >"$D/stop.out" 2>&1
	local stop_code=$? loaded=no alive=no again returned
	returned=$(db "select status || ' ' || attempts from jobs where id='$ID'")
	db "delete from jobs where id='$ID'"
	cat "$D/stop.out"
	svc_loaded && loaded=yes
	kill -0 "$new_pid" 2>/dev/null && alive=yes
	again=$(svc stop 2>&1)
	local again_code=$?
	[ "$stop_code $loaded $alive $again_code $returned" = "0 no no 0 queued 0" ] && [ ! -e "$D/sq/$SVC_LABEL.plist" ] && grep -q '실행 중이 아님' <<<"$again"
	report q $? "실행 중 stop=$stop_code, 작업(상태 차감)=$returned, 등록=$loaded, 프로세스=$alive, plist=$([ -e "$D/sq/$SVC_LABEL.plist" ] && echo 남음 || echo 없음), 다시 stop=$again_code '$again'"

	mkdir "$D/home"
	local out
	out=$(HOME=$D/home svc start 2>&1)
	start_code=$?
	echo "$out"
	loaded=no
	svc_loaded && loaded=yes
	[ "$start_code $loaded" = "1 no" ] && grep -q 'claude auth login' <<<"$out" && [ ! -e "$D/sq/$SVC_LABEL.plist" ]
	report r $? "로그아웃 HOME 의 start=$start_code, 등록=$loaded, 출력='$(tr '\n' ' ' <<<"$out")'"

	svc start >"$D/start.out" 2>&1 || { report s 1 "재시작 실패: $(cat "$D/start.out")"; return; }
	local addr=${URL#http://}
	kill "$SERVER_PID"
	wait "$SERVER_PID" 2>/dev/null
	SQUIDWARD_WORKER_TOKEN=$(openssl rand -hex 24) start_server --addr "$addr"
	for i in $(seq 200); do
		[ -z "$(svc_print pid)" ] && break
		sleep 0.1
	done
	# launchd 의 재시작 간격(10초)보다 오래 지켜봄.
	sleep 12
	pid=$(svc_print pid)
	local runs
	runs=$(svc_print runs)
	status=$(svc status 2>&1)
	status_code=$?
	echo "$status"
	svc logs | tail -3
	[ -z "$pid" ] && [ "$runs" = 1 ] && [ "$status_code" = 1 ] && grep -q '워커 멈춤: 서버가 워커 토큰을 거절' <<<"$status"
	report s $? "토큰 거절 뒤 pid=${pid:-없음}, launchd 실행 ${runs}회, status=$status_code '$(head -1 <<<"$status")'"
	svc stop >/dev/null 2>&1
}

# 저장된 설정만 쓰는 squidward 의 세션 쪽 실행. 환경 변수 토큰 없음.
session_env() { env -u SQUIDWARD_WORKER_TOKEN SQUIDWARD_HOME="$D/sq-mcp" "$@"; }
session_job() { jq -nc --arg p "$1" '{target:"session",prompt:$p}'; }
# 작업의 상태, 차감, 시도 수
state_of() { db "select status || ' ' || attempts || ' ' || (select count(*) from attempts where job_id = jobs.id) from jobs where id='$1'"; }

group_session() { # t, u, v, w
	start_server
	start_worker w "$HOME"
	echo "$WORKER_TOKEN" | session_env "$BIN" worker setup --server "$URL" --name poc-session >"$D/setup.out" 2>&1

	# w: 더 오래된 session 작업이 있어도 워커는 worker 작업만 가져감.
	submit "$(session_job 'Reply with exactly the word pong.')"
	local sid=$ID
	submit "$(job 'Reply with exactly the word pong.')"
	await "$ID"
	[ "$(field .status) $(state_of "$sid")" = "succeeded queued 0 0" ]
	report w $? "나중에 등록한 worker 작업 status=$(field .status), 먼저 등록한 session 작업(상태 차감 시도)=$(state_of "$sid")"

	# t: MCP 서버에 JSON-RPC 를 직접 보내는 성공 경로.
	printf '%s\n' \
		'{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"claude-code","version":"2.1.358"}}}' \
		'{"jsonrpc":"2.0","method":"notifications/initialized"}' \
		'{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
		'{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"next_job"}}' \
		'{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"finish_job","arguments":{"result":"pong from session"}}}' |
		session_env "$BIN" mcp >"$D/rpc.out" 2>"$D/mcp.log"
	local messages marked hits
	messages=$(jq -s 'map(select(.jsonrpc == "2.0")) | length' "$D/rpc.out")
	marked=$(jq -rs '[.[] | select(.id == 2) | .result.tools[] | select(._meta["anthropic/requiresUserInteraction"] == true) | .name] | join(",")' "$D/rpc.out")
	hits=$(grep -ciE "exactly the word|pong|$WORKER_TOKEN" "$D/mcp.log")
	call GET "/v1/jobs/$sid" "$BLOG_KEY" ""
	[ "$messages $(wc -l <"$D/rpc.out" | tr -d ' ') $marked $hits" = "4 4 finish_job 0" ] &&
		[ "$(field .status)" = succeeded ] && [ "$(field .result)" = "pong from session" ]
	report t $? "status=$(field .status), result=$(field .result), stdout ${messages}줄 모두 프로토콜, 승인 표시=$marked, MCP 로그의 토큰·본문 ${hits}줄"

	# u, v: 실제 claude 세션. 승인할 사람이 없는 -p 에서는 bypassPermissions 여도 전송 거부.
	submit "$(session_job 'Reply with exactly the word pong.')"
	local id=$ID i tools denied taken
	jq -nc --arg c "$BIN" --arg h "$D/sq-mcp" '{mcpServers:{squidward:{command:$c,args:["mcp"],env:{SQUIDWARD_HOME:$h}}}}' >"$D/mcp.json"
	mkdir "$D/cwd"
	echo "Call the squidward next_job tool once, answer the request it returns, then call finish_job once with that answer. Do not call any other tool." |
		(cd "$D/cwd" && session_env claude -p --model "$MODEL" --setting-sources "" --strict-mcp-config --mcp-config "$D/mcp.json" \
			--no-session-persistence --tools Read --permission-mode bypassPermissions --output-format stream-json --verbose) >"$D/claude.jsonl" 2>"$D/claude.log"
	tools=$(jq -r 'select(.type == "assistant") | .message.content[]? | select(.type == "tool_use") | .name' "$D/claude.jsonl" | tr '\n' ' ')
	denied=$(jq -r 'select(.type == "result") | .permission_denials[]?.tool_name' "$D/claude.jsonl" | sort -u | tr '\n' ' ')
	# MCP 서버의 반납은 claude 종료와 함께라 잠시 대기.
	for i in $(seq 50); do
		[ "$(db "select status from jobs where id='$id'")" = queued ] && break
		sleep 0.1
	done
	call GET "/v1/jobs/$id" "$BLOG_KEY" ""
	taken=$(db "select count(*) from attempts where job_id='$id'")
	[ "$taken" -ge 1 ] && grep -q mcp__squidward__finish_job <<<"$denied" && [ -z "$(field .result)" ] && [ "$(field .status)" != succeeded ]
	report u $? "호출한 도구=$tools, 거부=${denied:-없음}, 호출자의 status=$(field .status) result=$(field .result | head -c 40)"
	local released
	released=$(db "select kind || '(' || reason || ')' from attempts where job_id='$id' order by rowid desc limit 1")
	[ "$(state_of "$id") $released" = "queued 0 1 worker_error(세션 종료)" ]
	report v $? "claude 종료 뒤 작업(상태 차감 시도)=$(state_of "$id"), 마지막 시도=$released"
}

# 다른 호출자의 작업 조회가 없는 작업의 조회와 상태 코드, 본문까지 같은지 확인.
hidden_from() { # 호출자 키, 남의 작업 ID
	local missing
	call GET /v1/jobs/none "$1" ""
	missing="$CODE $BODY"
	call GET "/v1/jobs/$2?wait=30" "$1" ""
	[ "$CODE" = 404 ] && [ "$CODE $BODY" = "$missing" ]
}

group_keys() { # aa. claude 를 부르지 않음
	start_server
	local first second second_code id seen key_id revoke old alive hits
	# 실행 중인 서버에 새 프로그램 추가.
	first=$(issue_key news)
	call POST /v1/jobs "$first" "$(job 'Reply with exactly the word pong.')"
	second_code=$CODE id=$(field .id)
	second=$(issue_key news)
	call GET "/v1/jobs/$id" "$second" ""
	seen="$CODE $(field .status)"
	key_id=$(db "select id from keys where caller='news' order by rowid limit 1")
	revoke=$(admin_post "/keys/$key_id/revoke")
	call GET "/v1/jobs/$id" "$first" ""
	old="$CODE $BODY"
	call GET "/v1/jobs/$id" "$second" ""
	alive=$CODE
	hits=$(cat "$D/server.log" "$D"/jobs.db* | grep -caE "$first|$second")
	# news 는 같은 DB 파일 검색의 대조군.
	[ "$second_code" = 202 ] && [ -n "$second" ] && [ "$first" != "$second" ] && [ "$seen" = "200 queued" ] && [ "$revoke" = 303 ] &&
		[ "$old" = '401 {"error":"unauthorized"}' ] && [ "$alive" = 200 ] && [ "$hits" = 0 ] &&
		cat "$D"/jobs.db* | grep -qa news
	report aa $? "새 프로그램의 등록 $second_code, 두 번째 키의 조회 $seen, 폐기 $revoke 뒤 첫 키 ${old%% *}, 두 번째 키 $alive, DB 와 로그의 키 원문 ${hits}건"
}

group_callers() { # x, y, z
	start_server
	local first second other first_key other_key queued
	submit "$(job 'Reply with exactly the word apple.')" -H 'Idempotency-Key: poc-x'
	first=$ID first_key=$CODE
	submit "$(job 'Reply with exactly the word cherry.')"
	second=$ID
	call POST /v1/jobs "$REPORT_KEY" "$(job 'Reply with exactly the word banana.')" -H 'Idempotency-Key: poc-x'
	other=$(field .id) other_key=$CODE

	kill "$SERVER_PID"
	wait "$SERVER_PID" 2>/dev/null
	start_server
	queued=$(db "select group_concat(caller || ' ' || status, ', ') from (select * from jobs order by rowid)")
	call GET "/v1/jobs/$other" "$REPORT_KEY" ""
	[ "$queued" = "blog queued, blog queued, report queued" ] && [ "$(field .status)" = queued ]
	report x $? "서버 재시작 뒤 작업=$queued, report 의 조회 status=$(field .status)"

	start_worker w "$HOME"
	local apple cherry banana order
	await "$first"
	apple=$(field .result)
	await "$second"
	cherry=$(field .result)
	await "$other" "$REPORT_KEY"
	banana=$(field .result)
	order=$(sed -n 's/.*msg="job claimed".* caller=\([a-z]*\).*/\1/p' "$D/server.log" | tr '\n' ' ')
	[ "$first_key $other_key" = "202 202" ] && [ "$first" != "$other" ] &&
		grep -qi apple <<<"$apple" && grep -qi cherry <<<"$cherry" && grep -qi banana <<<"$banana" &&
		[ "$order" = "blog report blog " ]
	report y $? "같은 멱등 키 $first_key/$other_key, 다른 ID=$([ "$first" != "$other" ] && echo yes || echo no), blog=$(tr '\n' ' ' <<<"$apple $cherry"), report=$(tr '\n' ' ' <<<"$banana"), 배정 순서=$order"

	local blog_sees=hidden report_sees=hidden
	hidden_from "$BLOG_KEY" "$other" || blog_sees=visible
	hidden_from "$REPORT_KEY" "$first" || report_sees=visible
	[ "$blog_sees $report_sees" = "hidden hidden" ]
	report z $? "완료된 상대 작업의 조회: blog=$blog_sees, report=$report_sees, 응답 $CODE $BODY"
}

group_agent() { # ab
	start_server
	echo "$WORKER_TOKEN" | session_env "$BIN" worker setup --server "$URL" --name poc-agent >"$D/setup.out" 2>&1
	submit "$(session_job 'Reply with exactly the word pong.')"
	call POST /v1/jobs "$REPORT_KEY" "$(session_job 'config.txt 의 request_timeout 값을 알려줘.')"
	jq -nc --arg c "$BIN" --arg h "$D/sq-mcp" '{mcpServers:{squidward:{command:$c,args:["mcp"],env:{SQUIDWARD_HOME:$h}}}}' >"$D/mcp.json"
	mkdir -p "$D/cwd/.claude/agents"
	cp "$ROOT/agents/squidward.md" "$D/cwd/.claude/agents/"
	echo 'request_timeout = 47s' >"$D/cwd/config.txt"
	echo 'report 가 보낸 squidward 작업 하나 처리해 줘.' |
		(cd "$D/cwd" && CLAUDE_CODE_DISABLE_AUTO_MEMORY=1 session_env claude -p --model "$MODEL" --setting-sources project --strict-mcp-config \
			--mcp-config "$D/mcp.json" --no-session-persistence --tools Read,Grep,Glob,Agent --allowedTools 'mcp__squidward,Read(./**),Agent' \
			--output-format stream-json --verbose) >"$D/claude.jsonl" 2>"$D/claude.log"

	# 서브에이전트의 호출은 parent_tool_use_id 가 있음.
	local uses taken others sent denied
	uses=$(jq -c 'select(.type == "assistant") | (.parent_tool_use_id != null) as $sub | .message.content[]? | select(.type == "tool_use") | {sub: $sub, name, input}' "$D/claude.jsonl")
	taken=$(jq -r 'select(.name == "mcp__squidward__next_job") | (if .sub then "서브" else "메인" end) + ":" + (.input.program // "")' <<<"$uses" | sort -u | tr '\n' ' ')
	others=$(jq -r 'select(.sub and (.name | IN("Read", "Grep", "Glob", "mcp__squidward__next_job") | not)) | .name' <<<"$uses" | tr '\n' ' ')
	sent=$(jq -r 'select((.sub | not) and .name == "mcp__squidward__finish_job") | .input.result' <<<"$uses" | tr '\n' ' ')
	denied=$(jq -r 'select(.type == "result") | .permission_denials[]?.tool_name' "$D/claude.jsonl" | sort -u | tr '\n' ' ')
	[ "$taken" = "서브:report " ] && [ -z "$others" ] && grep -q 47 <<<"$sent" && [ "$denied" = "mcp__squidward__finish_job " ]
	report ab $? "가져온 곳:호출자=$taken, 서브의 다른 도구=${others:-없음}, 메인이 전송하려던 결과=$(head -c 80 <<<"$sent"), 거부=${denied:-없음}"

	# claude 가 남기는 서브에이전트 기록 중 이 임시 디렉터리의 것만 삭제.
	local records
	records=$HOME/.claude/projects/$(cd "$D/cwd" && pwd -P | sed 's/[^A-Za-z0-9]/-/g')
	if [ -d "$records" ]; then
		find "$records" -type f -path '*/subagents/agent-*.meta.json' -delete
		find "$records" -depth -type d -empty -delete
	fi
}

# ---- 실행 ----

START=$(date +%s)
(cd "$ROOT" && go build -o "$BIN" ./cmd/squidward) || exit 1
echo "claude $(claude --version), model $MODEL"

run_wave() { # 그룹 이름. claude 동시 실행 4개 이하가 되도록 묶음 단위 실행
	local g
	GROUPS_PIDS=()
	for g in "$@"; do
		(
			trap - EXIT
			D=$T/$g
			mkdir "$D"
			"group_$g"
		) >"$T/$g.out" 2>&1 &
		GROUPS_PIDS+=($!)
	done
	wait "${GROUPS_PIDS[@]}"
	GROUPS_PIDS=()
	for g in "$@"; do [ -s "$T/$g.out" ] && sed "s/^/  [$g] /" "$T/$g.out"; done
}

run_wave basic schema offline kill
run_wave model logout tools mention
run_wave admin service session callers keys
run_wave agent

failed=0
for s in $SCENARIOS; do
	if [ -f "$T/result.$s" ]; then cat "$T/result.$s"; else echo "FAIL $s: 결과 없음"; fi
	grep -qE '^(PASS|SKIP)' "$T/result.$s" 2>/dev/null || failed=$((failed + 1))
done
echo "실패 ${failed}건, 전체 $(($(date +%s) - START))초"
if [ "$failed" != 0 ]; then
	for log in "$T"/*/*.log "$T"/*/sq/*.log; do
		[ -e "$log" ] || continue
		mkdir -p "$FAILED_LOGS"
		cp "$log" "$FAILED_LOGS/$(basename "$(dirname "$log")")-${log##*/}"
	done
	echo "서버·워커 로그: $FAILED_LOGS"
fi
[ "$failed" = 0 ]
