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
| `GSMSV_INFRA_INTERNAL_CIDR` | VM 내부 IP 대역 (IPv4, 예 `192.0.2.0/24`). `POST /vms`의 `internal_ip`, 넣을 규칙이 있는 `PUT /network/vms/{vm_id}/ports`의 `internal_ip`가 이 대역 밖이면 400이다. Server의 IP 대역과 같게 둔다 |

### 가짜 모드

Proxmox·게이트웨이·Caddy·Kubernetes 없이 뜬다 (내부 API 규약 9장). `/readyz`의 네 검사는 늘 `up`이다.

```bash
export GSMSV_INFRA_SHARED_SECRET="$(openssl rand -hex 32)"
GSMSV_INFRA_FAKE=true GSMSV_INFRA_ADDR=127.0.0.1:8080 GSMSV_INFRA_INTERNAL_CIDR=192.0.2.0/24 go run ./cmd/engine
```

가짜 Proxmox·게이트웨이·Caddy는 메모리에만 있다. 엔진을 다시 띄우면 VM, 작업 기록, 포트 규칙, HTTPS 라우트가 모두 사라진다.

- 맡은 노드는 `node-a`, `node-b`다. 다른 노드 이름은 400이다
- 모든 노드에 모든 이미지(`image`)의 템플릿이 있다. 템플릿 디스크가 4GiB라서 `ssd_gb`가 4보다 작으면 작업이 `DISK_SHRINK_NOT_ALLOWED`로 실패한다
- Proxmox 동작 하나에 1초 걸린다. VM 만들기는 6초쯤, 지우기는 1초쯤이다
- 같은 노드의 만들기는 클론 단계를 하나씩 한다. 기다리는 작업의 `queue_position`은 앞에 선 작업 수다
- 가짜 운영체제는 종료 요청(`shutdown`·`reboot`)에 늘 따른다. `reboot`는 끄기와 켜기라서 2초쯤 걸린다
- 노드 현황(`GET /nodes`)의 `total`·`usage`는 명세 예시 값으로 고정이다. `configured`(VM 설정 사양 합계)와 `clone_queue_length`는 만든 VM과 기다리는 작업을 따라 바뀐다. 값은 10초 동안 캐시하고, `?refresh=true`면 바로 다시 읽는다

#### VM 한 줄기

서비스 사이 인증 헤더는 이 저장소에 적지 않는다. 비공개 문서의 헤더 이름을 `AUTH`에 넣는다.

```bash
AUTH="<인증 헤더 이름>: $GSMSV_INFRA_SHARED_SECRET"
BASE=http://127.0.0.1:8080

# 1. 만들기. 202 { job_id, status: queued, queue_position }
curl -s -X POST "$BASE/vms" -H "$AUTH" -H 'Idempotency-Key: op-7w8k9q0p1a2s' \
  -H 'Content-Type: application/json' -d '{
  "id": "vm-k3m9x2p7q4ta", "node": "node-a", "vmid": 101, "image": "ubuntu-24.04",
  "vcpu": 2, "memory_mb": 4096, "ssd_gb": 20, "internal_ip": "192.0.2.23",
  "cloud_init": {"user": "ubuntu", "hostname": "web",
    "password_hash": "$6$examplesalt0$2JfM0Ti.cvqr0bvAF6JTKw/umeKwk/d/Uv0fdIgBrV3HbBIBe0ciYjL7ka3fdoccr02qCQWzCTTyogwoLOoED0"}}'

# 2. 작업 조회. stage가 queued → cloning → configuring → booting → networking으로 바뀌고 status가 succeeded로 끝난다
curl -s "$BASE/jobs/<job_id>" -H "$AUTH"

# 3. 실제 상태. provisioned: true
curl -s "$BASE/vms/vm-k3m9x2p7q4ta" -H "$AUTH"

# 전원. action은 start·stop·shutdown·reboot이고, 이미 그 상태면 바로 성공한다
curl -s -X POST "$BASE/vms/vm-k3m9x2p7q4ta/power" -H "$AUTH" -H 'Idempotency-Key: op-9q8w7e6r5t4y' \
  -H 'Content-Type: application/json' -d '{"action": "shutdown"}'

# 사양 바꾸기. 보낸 칸만, 바꾼 뒤의 값으로. 켜진 VM의 vCPU·메모리는 다시 켤 때 적용되고 그동안 restart_required: true
curl -s -X PATCH "$BASE/vms/vm-k3m9x2p7q4ta/spec" -H "$AUTH" -H 'Idempotency-Key: op-3e4r5t6y7v8p' \
  -H 'Content-Type: application/json' -d '{"memory_mb": 8192, "ssd_gb": 40}'

# 4. 지우기. 작업은 queued → running → succeeded. 같은 Idempotency-Key로 다시 보내면 같은 작업을 준다
curl -s -X DELETE "$BASE/vms/vm-k3m9x2p7q4ta" -H "$AUTH" -H 'Idempotency-Key: op-8q4n6c3v2k7m'

# 5. 지운 뒤 조회와 다른 키의 지우기는 404 RESOURCE_NOT_FOUND
curl -s "$BASE/vms/vm-k3m9x2p7q4ta" -H "$AUTH"
```

#### 스냅샷

디스크만 담는 스냅샷이다. 작업은 `queued` → `running`이고, `GET /vms/{vm_id}`의 `snapshots`에 id가 보인다.

```bash
# 만들기. 켜진 VM에서도 찍는다. 같은 id가 이미 있으면 409 ALREADY_EXISTS
curl -s -X POST "$BASE/vms/vm-k3m9x2p7q4ta/snapshots" -H "$AUTH" -H 'Idempotency-Key: op-5t6y7u8p9a0s' \
  -H 'Content-Type: application/json' -d '{"id": "snap-7qz3m8k2"}'

# 되돌리기. 본문은 되돌린 뒤 맞출 사양(Server DB의 값)이다. 꺼진 VM만 받고(켜져 있으면 409 INVALID_STATE), 끝나도 꺼진 채로 둔다
curl -s -X POST "$BASE/vms/vm-k3m9x2p7q4ta/snapshots/snap-7qz3m8k2/restore" -H "$AUTH" -H 'Idempotency-Key: op-6y7a8p9s0d1f' \
  -H 'Content-Type: application/json' -d '{"vcpu": 2, "memory_mb": 8192, "ssd_gb": 40}'

# 지우기. 이미 없는 스냅샷이면 404 RESOURCE_NOT_FOUND
curl -s -X DELETE "$BASE/vms/vm-k3m9x2p7q4ta/snapshots/snap-7qz3m8k2" -H "$AUTH" -H 'Idempotency-Key: op-7a8p9s0d1f2g'
```

- 같은 노드의 스냅샷 작업(만들기·지우기·되돌리기)은 한 번에 하나씩 한다. 기다리는 작업의 `queue_position`이 채워지고, 클론 줄과 따로라 `clone_queue_length`에는 들어가지 않는다
- 되돌리면 디스크 내용만 찍은 때로 돌아간다. vCPU·메모리·디스크 크기는 본문 값으로 맞춘다. 디스크는 줄이지 않아서, 지금 디스크보다 작은 `ssd_gb`는 422 `DISK_SHRINK_NOT_ALLOWED`다
- 사양 맞추기에서 실패해도 같은 본문으로 다시 보내면 디스크 내용과 사양이 모두 맞는다

#### 노드 조회

```bash
# 노드 현황. 만들기 직후처럼 지금 값이 필요하면 ?refresh=true
curl -s "$BASE/nodes" -H "$AUTH"

# 그 노드에 실제로 있는 VM. 캐시를 쓰지 않는다. 맡지 않은 노드는 404
curl -s "$BASE/nodes/node-a/vms" -H "$AUTH"
```

#### 포트포워딩

선언형 맞추기라 멱등 키 없이 동기로 200을 답한다. 본문은 이 VM의 포트 규칙 전체다. 값이 모두 같은 규칙은 그대로 두고, 값이 바뀐 규칙은 지우고 다시 넣는다 (`removed`·`added`에 하나씩 센다). VM이 아직 없어도 규칙은 들어간다.

```bash
# 규칙 셋을 넣는다. 200 { applied: true, added: 2, removed: 0 }
curl -s -X PUT "$BASE/network/vms/vm-k3m9x2p7q4ta/ports" -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"internal_ip": "192.0.2.23", "ports": [
  {"id": "port-5q8w3n7z", "external": 40001, "internal": 22, "protocol": "tcp", "allowed_source": null},
  {"id": "port-2x7c5v9b", "external": 40002, "internal": 8080, "protocol": "tcp", "allowed_source": "203.0.113.0/24"}]}'

# 모두 지운다 (VM을 지울 때)
curl -s -X PUT "$BASE/network/vms/vm-k3m9x2p7q4ta/ports" -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"internal_ip": "192.0.2.23", "ports": []}'
```

가짜 게이트웨이는 규칙을 기억만 하고 패킷은 넘기지 않는다. 다른 VM의 규칙이 쓰는 외부 포트를 보내면 프로토콜이 달라도 409 `PORT_TAKEN`이고 아무것도 바뀌지 않는다.

#### 방화벽

선언형 맞추기라 멱등 키 없이 동기로 200을 답한다. 본문은 이 VM의 규칙 전체이고, 같은 본문을 다시 보내면 `added`·`removed`가 0이다. 목록에 없는 규칙은 지워진다.

```bash
# 규칙 셋을 넣는다. 200 { applied: true, added: 3, removed: 0 }
curl -s -X PUT "$BASE/network/vms/vm-k3m9x2p7q4ta/firewall" -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"enabled": true, "rules": [
  {"id": "fwrule-7m3k9p2x", "action": "accept", "direction": "in", "protocol": "tcp", "dport": "80", "source": "203.0.113.0/24"},
  {"id": "fwrule-4n8q2w6z", "action": "accept", "direction": "in", "protocol": "tcp", "dport": "8000:8100", "source": null},
  {"id": "fwrule-9c3v5b7x", "action": "drop", "direction": "in", "protocol": "icmp", "dport": null, "source": null}]}'

# 모두 지운다 (VM을 지울 때). VM이 이미 없어도 이 본문은 200이다
curl -s -X PUT "$BASE/network/vms/vm-k3m9x2p7q4ta/firewall" -H "$AUTH" \
  -H 'Content-Type: application/json' -d '{"enabled": false, "rules": []}'
```

가짜 방화벽은 켜짐 여부와 규칙 목록만 기억하고 패킷은 거르지 않는다. 규칙은 지연 없이 바로 들어간다 (동기 응답이 8초를 넘지 않게). VM을 만들거나 지우는 작업이 끝나지 않았으면 409 `INVALID_STATE`다.

#### HTTPS 라우트

활성 도메인 연결 전체를 보내면 Caddy 사용자 라우트를 그 목록으로 한 번에 바꾼다. 200 `{ applied: true }`이고, 빈 목록이면 사용자 라우트를 모두 뺀다.

```bash
curl -s -X PUT "$BASE/https/routes" -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"routes": [{"id": "domain-4k8m2q9t", "host": "my-app.example.com", "upstream": "192.0.2.23:8080"}]}'
```

가짜 Caddy는 라우트를 기억만 하고 요청은 넘기지 않는다. `host`는 소문자 도메인 이름이어야 하고 IP·와일드카드(`*.`)는 400이다. `upstream`은 `IP:포트`이고, 루프백·링크 로컬처럼 밖으로 열면 안 되는 주소는 400이다.

#### 오류 흉내 (`X-Fake-Fail`)

요청 헤더에 `X-Fake-Fail: {code}`를 실으면 그 code의 오류로 답한다 (예: `UPSTREAM_UNAVAILABLE`이면 503). code 목록은 내부 API 규약 5.3이고, 목록에 없는 값이면 400 `INVALID_REQUEST`다. 헬스 체크는 이 헤더를 보지 않는다.

명세가 작업 오류로만 알리는 code는 바로 답하지 않는다. 202로 받은 뒤 작업이 그 code를 내는 단계에서 실패한다. 실제와 같은 길이라 Server의 작업 실패 처리를 시험할 수 있다.

| 요청 | 작업 실패로 흉내 내는 code |
|---|---|
| `POST /vms` | `VMID_TAKEN`, `NODE_CAPACITY`, `TEMPLATE_NOT_FOUND`, `DISK_SHRINK_NOT_ALLOWED`, `GUEST_INIT_FAILED`. 만들다 만 VM은 지워진다 |
| `POST /vms/{vm_id}/power` | `NODE_CAPACITY`. 켜기(`start`·`reboot`)에서 실패하고 VM은 꺼진 채로 남는다. 켜기가 없는 요청(`stop`·`shutdown`, 이미 켜진 VM의 `start`)은 실제처럼 그대로 성공한다 |
| `PATCH /vms/{vm_id}/spec` | `NODE_CAPACITY`. 디스크 늘리기에서 실패하고 아무것도 바뀌지 않는다. 디스크를 늘리지 않는 요청은 실제처럼 그대로 성공한다 |

`UPSTREAM_TIMEOUT`처럼 동기 오류이기도 한 code는 어느 요청에서든 바로 답한다 (규약 9장). 조회와 방화벽 맞추기 같은 동기 요청은 모든 code가 바로 답한다.

### 실제 Proxmox 시험

실제 Proxmox 클라이언트(`internal/proxmox/real.go`)는 만드는 중이다 (#28). 지금은 읽기(노드 현황, 노드의 VM 목록, 이름으로 VM 찾기)만 있고 엔진은 아직 가짜 모드로만 뜬다. 아래 환경 변수를 넣으면 가짜와 같은 시험이 실제 Proxmox에도 돈다. 시험 풀을 바꾸지 않는다. 변수가 없으면 건너뛰므로 CI에서는 돌지 않는다.

```sh
go test ./internal/proxmox -run TestReads -v
```

| 이름 | 뜻 |
|---|---|
| `GSMSV_INFRA_PROXMOX_NODES` | 맡을 노드와 그 API 주소. `노드=https://호스트:포트`를 쉼표로 잇는다 (예 `node-a=https://192.0.2.10:8006`). 노드 이름은 Proxmox의 노드 이름과 같아야 한다. 노드가 한 클러스터로 묶여 있지 않아서 노드마다 주소가 따로다 |
| `GSMSV_INFRA_PROXMOX_TOKENS` | 노드마다의 API 토큰. `노드=사용자@영역!토큰id=비밀`을 쉼표로 잇는다. 저장소·이슈·PR에 쓰지 않는다 |
| `GSMSV_INFRA_PROXMOX_STORAGE` | VM 디스크를 두는 저장소 이름. 모든 노드가 같은 이름을 쓴다 |
| `GSMSV_INFRA_PROXMOX_CA_FILE` | Proxmox 인증서를 믿을 CA 묶음(PEM) 파일. 자체 서명 인증서면 노드마다의 `/etc/pve/pve-root-ca.pem`을 이어 붙인다. 비우면 시스템 인증서만 믿는다. 인증서 검사는 끄지 않는다 |

토큰에는 시험에 필요한 권한만 준다. 읽기에는 `Sys.Audit`(`/nodes/{노드}`), `VM.Audit`(VM 또는 시험 풀), `Datastore.Audit`(`/storage/{저장소}`)가 필요하다. VM 목록과 노드의 사양 합계에는 토큰이 `VM.Audit`으로 볼 수 있는 VM만 들어간다.
