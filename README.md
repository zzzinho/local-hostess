# squidward

LLM API를 쓸 수 없는 환경의 프로그램이, 외부에 노출하지 않은 내 머신의 LLM을 비동기로 쓰게 하는 셀프 호스팅 서비스.

> **상태: PoC 단계.** 작업 등록, 워커 실행, 결과 조회, 관리자 웹 UI, 워커 관리 CLI까지 동작. 아래 설명은 첫 버전의 목표이며 일부는 미구현([아직 없는 것](#아직-없는-것)).

## 목적

LLM을 쓸 수 있는 머신과 LLM이 필요한 프로그램의 환경이 서로 다른 경우를 위한 도구. 머신에 포트를 여는 방법은 간단하지만 개인 머신의 외부 노출이 문제.

squidward의 해법은 둘 사이의 작업 큐.

- 프로그램: 서버에 프롬프트 등록
- LLM 머신: 서버에 접속해 작업을 가져와 실행
- LLM 머신으로 들어오는 연결 없음
- 머신이 자는 동안 작업은 큐에서 대기

squidward가 필요 없는 경우:

- LLM API 키가 있고 프로그램에서 API 접속이 가능한 경우: API 직접 호출 권장
- 프로그램과 LLM 머신을 같은 VPN에 둘 수 있는 경우: 더 단순하고 빠른 직접 연결 권장

## 구조

```mermaid
flowchart LR
    caller["호출 프로그램"]
    admin["관리자 브라우저"]

    subgraph server_host["서버: 호출 환경에서 접속 가능한 곳"]
        api["작업 API"]
        ui["관리자 웹 UI<br/>별도 포트"]
        db[("SQLite<br/>작업 큐와 결과")]
        api --> db
        ui --> db
    end

    subgraph llm_host["LLM 머신: 포트를 열지 않음"]
        worker["워커"]
        claude["claude -p"]
        worker --> claude
    end

    caller -- "작업 등록, 결과 조회" --> api
    worker -- "작업 가져오기, 결과 보고" --> api
    admin -- "상태 확인, 작업 정리" --> ui
```

화살표는 연결을 거는 방향. LLM 머신 밖에서 안으로 들어가는 화살표 없음.

| 구성 요소 | 역할 |
|---|---|
| 서버 | 작업 저장, 워커에 작업 배정, 결과 반환. 큐는 SQLite 테이블 |
| 워커 | LLM 머신에서 실행. 서버에서 가져온 작업을 `claude -p`로 처리. 도구, 개인 설정, `@경로` 파일 읽기는 비활성화 |
| 관리자 웹 UI | 워커 상태, 대기 중인 작업, 실패 이유 표시. 작업 취소와 다시 실행 |

서버, 워커, 웹 UI 모두 바이너리 하나에 포함.

## 실행

필요한 것:

- Go 1.27
- LLM 머신에 로그인한 Claude Code. 확인한 버전은 macOS의 2.1.358

```sh
go build ./cmd/squidward
```

### 1. 서버

호출 프로그램과 LLM 머신이 모두 접속할 수 있는 곳에서 실행. 토큰 셋은 서로 다른 값.

```sh
export SQUIDWARD_CALLER_TOKEN=$(openssl rand -hex 32)
export SQUIDWARD_WORKER_TOKEN=$(openssl rand -hex 32)
export SQUIDWARD_ADMIN_TOKEN=$(openssl rand -hex 32)
./squidward server
```

기본 주소는 `http://127.0.0.1:8080`. 다른 머신에서 접속하려면 앞단에 TLS 리버스 프록시 필요.

### 2. 워커

LLM 머신에서 실행. `setup`은 서버 주소, 워커 토큰(서버의 `SQUIDWARD_WORKER_TOKEN` 값), 워커 이름을 묻고, 접속을 확인한 뒤 저장.

```sh
./squidward worker setup
./squidward worker start    # macOS. 그 밖의 운영체제는 ./squidward worker run
./squidward worker status
```

| 명령 | 동작 |
|---|---|
| `worker setup` | 서버 주소, 워커 토큰, 이름 저장. 다시 실행하면 빈 입력은 기존 값 유지 |
| `worker start` | 설정, `claude`, 로그인, 서버, 토큰을 점검하고 백그라운드 실행. 다음 로그인부터 자동 시작 |
| `worker stop` | 하던 작업을 서버에 반납하고 정지. 자동 시작 해제 |
| `worker status` | 지금 일할 수 있는지와 이유, 해결 명령. 정상이면 exit 0, 아니면 1 |
| `worker logs` | 최근 로그. `-f`로 이어 보기 |
| `worker run` | 터미널에서 직접 실행. 설정은 `worker run -h` |

- `start`, `stop`은 macOS(`launchd`)만 지원
- `squidward`를 업그레이드하거나 설정을 바꾼 뒤에는 `worker start`를 다시 실행
- 설정과 로그의 위치는 macOS의 `~/Library/Application Support/squidward`, Linux의 `~/.config/squidward`. 토큰이 든 설정 파일의 권한은 0600
- 환경 변수 `SQUIDWARD_SERVER`, `SQUIDWARD_WORKER_TOKEN`, `SQUIDWARD_WORKER_NAME`은 `setup`과 `run`에서 저장된 값보다 우선. 백그라운드 워커에는 미전달
- `squidward` 실행 파일을 옮기면 `worker start` 재실행 필요
- 시험용으로 `SQUIDWARD_HOME`을 지정하면 설정, 상태, 로그, 서비스 등록이 실제 설치와 분리

### 3. 작업 보내기

`<호출자 토큰>`은 서버의 `SQUIDWARD_CALLER_TOKEN` 값.

```sh
curl -s http://127.0.0.1:8080/v1/jobs \
  -H "Authorization: Bearer <호출자 토큰>" \
  -d '{"model":"haiku","prompt":"Say hello."}'

curl -s "http://127.0.0.1:8080/v1/jobs/<id>?wait=30" \
  -H "Authorization: Bearer <호출자 토큰>"
```

### 전체 시나리오 확인

실제 `claude`를 호출하므로 구독 한도 사용. 추가로 `curl`, `jq`, `sqlite3`, `lsof`, `openssl` 필요. macOS에서는 `launchd`에 임시 서비스를 등록했다가 해제.

```sh
scripts/poc.sh
```

### 관리자 웹 UI

서버가 API와 다른 포트에서 제공. 기본 주소는 `http://127.0.0.1:8081`, 로그인에는 `SQUIDWARD_ADMIN_TOKEN` 사용.

- 개요: 지금 작업이 처리되는지, 워커별 상태와 멈춘 이유, 로그인 만료, 상태별 작업 수, 최근 실패
- 작업: 상태별 목록, 요청과 결과, 시도 이력, 토큰 수
- 조작: 대기 작업 취소, 실패 작업 다시 실행

설정:

- `server --admin-addr <주소>`: 관리자 UI의 주소. 빈 문자열(`--admin-addr=""`)이면 비활성
- 토큰 셋은 서로 다른 값. UI를 켠 상태에서 관리자 토큰이 없으면 서버 실행 불가
- 화면에 보이는 워커 이름은 `worker setup`에서 지정. 기본값은 hostname
- 세션은 12시간 뒤 종료. 서버를 다시 시작해도 종료

서버의 임대 시간(`--lease`)은 워커의 하트비트 간격(`--heartbeat`)보다 길어야 함. 나머지 설정은 `server -h`, `worker run -h`로 확인.

DB 스키마의 이전 기능은 아직 없음. 스키마 버전이 다른 DB 파일이면 서버가 이유를 출력하고 종료.

### 아직 없는 것

- 완료 7일 뒤 프롬프트와 결과 삭제. PoC에서는 계속 보관
- 작업 중 잠자기 방지(`caffeinate`)
- 컨테이너 이미지
- 서버와 워커의 버전 확인
- 토큰 생성 명령
- `claude -p` 이외의 실행부

## 주의사항

### 약관

- **구독 로그인으로 띄운 서버를 다른 사람에게 여는 것은 금지.** Claude 구독 자격증명으로 다른 사용자의 요청을 대신 처리하는 것은 [약관](https://code.claude.com/docs/en/legal-and-compliance) 위반. 운영자 한 명이 자기 프로그램에 쓰는 것이 squidward의 전제.
- **개인 자동화의 허용 여부는 보장 불가.** 구독 한도의 전제는 일반적인 개인 사용. 약관 확인과 판단은 운영자의 몫.
- **Claude 로그인 정보는 다루지 않음.** 읽기와 서버 전송 모두 없음. Claude Code 설치와 로그인은 운영자가 직접 할 일.

### 보안과 개인정보

- **서버 앞단에 TLS 필수.** 서버는 평문 HTTP로 수신. 리버스 프록시 없이 외부에 열면 토큰과 프롬프트가 그대로 노출.
- **관리자 웹 UI 포트의 인터넷 공개 금지.** 보관 중인 모든 프롬프트와 결과가 보이는 화면. 원격 접속은 SSH 포트 포워딩이나 VPN 사용.
- **프롬프트와 결과는 서버 디스크에 평문 저장.** 기본 보관 기간은 완료 후 7일.
- **로그인한 계정의 이메일과 작업 디렉터리 경로가 모델에 노출.** 답변에 섞여 나올 가능성 있음.
- **개인 파일이 없는 별도 OS 계정에서 워커 실행 권장.** 프롬프트로 LLM 머신의 파일을 읽는 경로는 막았지만, 이 차단은 Claude Code의 동작에 의존. Claude Code를 올린 뒤에는 `scripts/poc.sh`로 재확인 필요.
- **회사 망에서는 조직 정책 확인이 먼저.** 프롬프트가 호출 환경 밖으로 나가는 구조.

### 동작

- **응답 시간 보장 없음.** LLM 머신이 깨어 있을 때만 실행. 기본 24시간 안에 실행되지 못한 작업은 만료.
- **같은 프롬프트의 중복 실행 가능.** 실행 중에 머신이 멈추면 재시도.
- **평소에 쓰는 Claude 한도를 공유.** 작업이 몰리면 직접 쓰는 Claude Code도 한도에 걸릴 가능성.
- **OpenAI·Anthropic API와 호환되지 않음.** `temperature`, `max_tokens`, 스트리밍, 도구 사용 미지원.
- **Claude Code 업데이트로 동작이 깨질 가능성.** `claude -p`의 기본값이 구독 로그인을 읽지 않는 모드로 바뀔 예정.

## 문서

- [DESIGN.md](DESIGN.md): 설계 결정과 이유, 버린 대안, 위험

## 이름

주문을 받아 주방에 넘기는 계산원에서 따온 이름. 스폰지밥의 저작권자와 관련 없는 독립 프로젝트.

## 라이선스

[MIT](LICENSE)
