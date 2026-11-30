# GSMSV-Infra-V2

[ GSMSV-V2 | Infra ] GSMSV V2 Proxmox & kubernetes 연동 실행 엔진

GSMSV v2에서 Proxmox·Kubernetes를 다루는 실행 엔진(Go)이다. 아직 개발 전이며, 첫 코드는 인프라 담당이 만든다.

## GSMSV v2 저장소

| 저장소 | 내용 |
|---|---|
| [GSMSV-Server-V2](https://github.com/GSMSV/GSMSV-Server-V2) | API 서버 (Kotlin) |
| [GSMSV-Client-V2](https://github.com/GSMSV/GSMSV-Client-V2) | 웹 콘솔 (React) |
| [GSMSV-Infra-V2](https://github.com/GSMSV/GSMSV-Infra-V2) | Proxmox·Kubernetes를 다루는 실행 엔진 (Go) |
| [GSMSV-Contracts-V2](https://github.com/GSMSV/GSMSV-Contracts-V2) | 저장소끼리 함께 쓰는 약속 (API 명세, 자원 이름 규칙) |

## 참여하기

- 협업 규칙: [CONTRIBUTING](.github/CONTRIBUTING.md)
- 보안 문제 신고: [SECURITY](.github/SECURITY.md)

## 개발

- Go 버전은 `go.mod`의 `go` 줄을 따른다
- 실행: 아래 환경 변수를 넣고 `go run ./cmd/engine`. 기본값이 없어서 하나라도 빠지면 시작하지 않는다
- 검사: `gofmt -l .`, `go vet ./...`, `go test -race ./...`. PR마다 CI가 같은 검사를 돌린다
- 빌드: `go build -o bin/ ./cmd/...`
- 패키지마다 맡는 일은 `internal/` 아래 각 폴더의 `doc.go`에 적었다

### 환경 변수

| 이름 | 뜻 |
|---|---|
| `GSMSV_INFRA_ADDR` | 요청을 받을 주소 (`호스트:포트`) |
| `GSMSV_INFRA_SHARED_SECRET` | Server와 나눠 가진 서비스 사이 인증 시크릿. 저장소·이슈·PR에 쓰지 않는다 |
| `GSMSV_INFRA_FAKE` | `true`면 가짜 모드. 아직 가짜 모드만 있어서 `true`가 아니면 시작하지 않는다 |

### 가짜 모드

Proxmox·게이트웨이·Caddy·Kubernetes 없이 뜬다 (내부 API 규약 9장). `/readyz`의 네 검사는 늘 `up`이다.

```bash
export GSMSV_INFRA_SHARED_SECRET="$(openssl rand -hex 32)"
GSMSV_INFRA_FAKE=true GSMSV_INFRA_ADDR=127.0.0.1:8080 go run ./cmd/engine
```

요청 헤더에 `X-Fake-Fail: {code}`를 실으면 그 code의 오류로 답한다 (예: `UPSTREAM_UNAVAILABLE`이면 503). code 목록은 내부 API 규약 5.3이고, 목록에 없는 값이면 400 `INVALID_REQUEST`다. 헬스 체크는 이 헤더를 보지 않는다.
