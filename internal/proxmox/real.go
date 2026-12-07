package proxmox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
)

// provisionedTag는 만들기를 끝까지 마친 VM에 붙이는 Proxmox 태그다 (VM.Provisioned).
const provisionedTag = "gsmsv-provisioned"

// restartKeys는 켜진 VM에서 바꾸면 다시 켤 때까지 적용을 기다리는 설정 키다 (VM.Pending).
var restartKeys = []string{"cores", "sockets", "vcpus", "memory"}

// Real은 Proxmox API를 부르는 Client다. 노드는 한 클러스터로 묶여 있지 않아서 노드마다 주소와 API 토큰이 따로다 (규약 2.1).
type Real struct {
	hc      *http.Client
	nodes   map[string]endpoint
	storage string
}

type endpoint struct {
	url string // https://호스트:포트
	// token은 PVEAPIToken 값(사용자@영역!토큰id=비밀)이다. 로그·오류에 넣지 않는다.
	token string
}

// FromEnv는 환경 변수로 Real을 만든다. 주소와 토큰은 환경 변수로만 받는다 (README 실제 Proxmox).
func FromEnv() (*Real, error) {
	urls, err := pairs("GSMSV_INFRA_PROXMOX_NODES")
	if err != nil {
		return nil, err
	}
	tokens, err := pairs("GSMSV_INFRA_PROXMOX_TOKENS")
	if err != nil {
		return nil, err
	}
	if len(urls) == 0 {
		return nil, errors.New("GSMSV_INFRA_PROXMOX_NODES is required")
	}
	c := &Real{nodes: map[string]endpoint{}, storage: os.Getenv("GSMSV_INFRA_PROXMOX_STORAGE")}
	if c.storage == "" {
		return nil, errors.New("GSMSV_INFRA_PROXMOX_STORAGE is required")
	}
	for name, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || strings.Trim(u.Path, "/") != "" {
			return nil, fmt.Errorf("GSMSV_INFRA_PROXMOX_NODES: node %q needs an https://host:port address", name)
		}
		token := tokens[name]
		user, secret, ok := strings.Cut(token, "=")
		if !ok || secret == "" || !strings.Contains(user, "!") {
			return nil, fmt.Errorf("GSMSV_INFRA_PROXMOX_TOKENS: node %q needs a user@realm!tokenid=secret token", name)
		}
		c.nodes[name] = endpoint{url: u.Scheme + "://" + u.Host, token: token}
	}
	for name := range tokens {
		if _, ok := urls[name]; !ok {
			return nil, fmt.Errorf("GSMSV_INFRA_PROXMOX_TOKENS: node %q is not in GSMSV_INFRA_PROXMOX_NODES", name)
		}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if f := os.Getenv("GSMSV_INFRA_PROXMOX_CA_FILE"); f != "" {
		pem, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("GSMSV_INFRA_PROXMOX_CA_FILE: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("GSMSV_INFRA_PROXMOX_CA_FILE: no PEM certificate")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	c.hc = &http.Client{Transport: tr}
	return c, nil
}

// pairs는 `이름=값,이름=값` 꼴의 환경 변수를 읽는다. 값은 첫 `=` 뒤 전부라 토큰처럼 `=`가 들어 있어도 된다.
// 값이 비밀일 수 있어서 오류에 값을 넣지 않는다.
func pairs(key string) (map[string]string, error) {
	m := map[string]string{}
	v := os.Getenv(key)
	if v == "" {
		return m, nil
	}
	for item := range strings.SplitSeq(v, ",") {
		name, val, ok := strings.Cut(strings.TrimSpace(item), "=")
		if !ok || name == "" || val == "" {
			return nil, fmt.Errorf("%s: want comma-separated node=value items", key)
		}
		if _, dup := m[name]; dup {
			return nil, fmt.Errorf("%s: node %q appears twice", key, name)
		}
		m[name] = val
	}
	return m, nil
}

// get은 node의 Proxmox API `/nodes/{node}` 아래 path를 불러 응답의 data를 T로 읽는다.
// 맡지 않은 노드는 RESOURCE_NOT_FOUND, 닿지 않으면 UPSTREAM_UNAVAILABLE이다. ctx가 끝나 멈췄으면 ctx 오류를 그대로 준다.
// 그 밖의 실패(인증, 권한, Proxmox 안의 오류)는 code 없는 오류라 INTERNAL이 된다.
func get[T any](ctx context.Context, c *Real, node, path string) (T, error) {
	var body struct {
		Data T `json:"data"`
	}
	ep, ok := c.nodes[node]
	if !ok {
		return body.Data, &job.Error{Code: "RESOURCE_NOT_FOUND"}
	}
	where := "proxmox " + node + " " + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.url+"/api2/json/nodes/"+url.PathEscape(node)+path, nil)
	if err != nil {
		return body.Data, fmt.Errorf("%s: %w", where, err)
	}
	req.Header.Set("Authorization", "PVEAPIToken="+ep.token)
	resp, err := c.hc.Do(req)
	switch {
	case err != nil && ctx.Err() != nil:
		return body.Data, fmt.Errorf("%s: %w", where, ctx.Err())
	case err != nil:
		return body.Data, fmt.Errorf("%s: %w: %w", where, &job.Error{Code: "UPSTREAM_UNAVAILABLE"}, err)
	}
	defer resp.Body.Close()
	switch {
	// 502 이상은 앞단이 Proxmox API에 닿지 못했다는 뜻이다. pveproxy는 뒤의 API 데몬에 닿지 못하면 AnyEvent::HTTP의
	// 연결 오류 code(595 등)를 그대로 준다. Proxmox 안의 오류는 500이다.
	case resp.StatusCode >= http.StatusBadGateway:
		return body.Data, fmt.Errorf("%s: %w: %s", where, &job.Error{Code: "UPSTREAM_UNAVAILABLE"}, resp.Status)
	case resp.StatusCode != http.StatusOK:
		// Proxmox는 오류 문장을 상태 줄에 담는다.
		return body.Data, fmt.Errorf("%s: %s", where, resp.Status)
	}
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		return body.Data, fmt.Errorf("%s: %w", where, err)
	}
	return body.Data, nil
}

func (c *Real) Nodes() []string { return slices.Sorted(maps.Keys(c.nodes)) }

// Storage는 VM 디스크를 두는 저장소다. 모든 노드·이미지가 같은 이름의 저장소를 쓴다.
func (c *Real) Storage(string, string) string { return c.storage }

func (c *Real) NodeStatus(ctx context.Context, node string) (NodeStatus, error) {
	st, err := get[struct {
		CPU     number `json:"cpu"` // 0~1
		Uptime  number `json:"uptime"`
		CPUInfo struct {
			Cores number `json:"cores"` // 모든 소켓의 물리 코어 합
			CPUs  number `json:"cpus"`
		} `json:"cpuinfo"`
		Memory struct {
			Total number `json:"total"`
			Used  number `json:"used"`
		} `json:"memory"`
	}](ctx, c, node, "/status")
	if err != nil {
		return NodeStatus{}, err
	}
	disk, err := get[struct {
		Total number `json:"total"`
	}](ctx, c, node, "/storage/"+url.PathEscape(c.storage)+"/status")
	if err != nil {
		return NodeStatus{}, err
	}
	return NodeStatus{
		CPUCores: int(st.CPUInfo.Cores), CPUThreads: int(st.CPUInfo.CPUs),
		MemoryMB: mib(st.Memory.Total), SSDGB: int(disk.Total) >> 30,
		CPUPercent: float64(st.CPU) * 100, MemoryUsedMB: mib(st.Memory.Used), UptimeSec: int(st.Uptime),
	}, nil
}

// VMs는 VM 목록 한 번으로 답한다 (Client.VMs). 토큰이 볼 수 있는(VM.Audit) VM만 나온다.
func (c *Real) VMs(ctx context.Context, node string) ([]VM, error) {
	list, err := get[[]struct {
		VMID     number `json:"vmid"`
		Name     string `json:"name"`
		Status   string `json:"status"`
		CPUs     number `json:"cpus"`
		MaxMem   number `json:"maxmem"`  // 바이트
		MaxDisk  number `json:"maxdisk"` // 부팅 디스크 크기, 바이트
		Template number `json:"template"`
		Lock     string `json:"lock"`
	}](ctx, c, node, "/qemu")
	if err != nil {
		return nil, err
	}
	vms := make([]VM, 0, len(list))
	for _, e := range list {
		vms = append(vms, VM{
			Ref: Ref{Node: node, VMID: int(e.VMID)}, Name: e.Name, Running: e.Status == "running",
			VCPU: int(e.CPUs), MemoryMB: mib(e.MaxMem), DiskGB: int(e.MaxDisk) >> 30,
			Lock: e.Lock, Template: e.Template != 0,
		})
	}
	slices.SortFunc(vms, func(a, b VM) int { return a.VMID - b.VMID })
	return vms, nil
}

// Find는 모든 노드의 VM 목록을 함께 묻는다. 답하지 않는 노드를 기다리느라 다른 노드의 VM을 놓치지 않으려는 것이다.
// 찾지 못했는데 실패한 노드가 있으면 그 오류를 준다. 없다고 답하면 Server가 기록을 지우기 때문이다 (규약 2.1).
func (c *Real) Find(ctx context.Context, name string) (VM, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		vms []VM
		err error
	}
	answers := make(chan answer, len(c.nodes))
	for node := range c.nodes {
		go func() {
			vms, err := c.VMs(ctx, node)
			answers <- answer{vms, err}
		}()
	}
	var failed error
	for range c.nodes {
		a := <-answers
		if a.err != nil {
			if failed == nil {
				failed = a.err
			}
			continue
		}
		if i := slices.IndexFunc(a.vms, func(v VM) bool { return v.Name == name }); i >= 0 {
			return c.detail(ctx, a.vms[i])
		}
	}
	if failed != nil {
		return VM{}, failed
	}
	return VM{}, &job.Error{Code: "RESOURCE_NOT_FOUND"}
}

// detail은 목록에 없는 값을 v에 채운다. 적용 대기 값까지 넣은 vCPU·메모리, 적용 대기 여부, 만들기 끝 표시, 스냅샷이다.
func (c *Real) detail(ctx context.Context, v VM) (VM, error) {
	base := "/qemu/" + strconv.Itoa(v.VMID)
	items, err := get[[]struct {
		Key     string `json:"key"`
		Value   *text  `json:"value"`
		Pending *text  `json:"pending"`
		Delete  number `json:"delete"`
	}](ctx, c, v.Node, base+"/pending")
	if err != nil {
		return VM{}, err
	}
	cfg := map[string]string{} // 다음에 켤 때의 설정
	for _, it := range items {
		switch {
		case it.Pending != nil:
			cfg[it.Key] = string(*it.Pending)
		case it.Delete == 0 && it.Value != nil:
			cfg[it.Key] = string(*it.Value)
		}
		v.Pending = v.Pending || slices.Contains(restartKeys, it.Key) && (it.Pending != nil || it.Delete != 0)
	}
	if v.VCPU, v.MemoryMB, err = spec(cfg); err != nil {
		return VM{}, fmt.Errorf("proxmox %s %s: %w", v.Node, base, err)
	}
	v.Provisioned = slices.Contains(strings.FieldsFunc(cfg["tags"], func(r rune) bool { return r == ';' || r == ',' || r == ' ' }), provisionedTag)

	snaps, err := get[[]struct {
		Name string `json:"name"`
	}](ctx, c, v.Node, base+"/snapshot")
	if err != nil {
		return VM{}, err
	}
	v.Snapshots = nil
	for _, s := range snaps {
		if s.Name != "current" { // 지금 VM을 가리키는 항목이다
			v.Snapshots = append(v.Snapshots, s.Name)
		}
	}
	return v, nil
}

// spec은 설정의 vCPU 수와 메모리(MiB)다. 값이 없으면 Proxmox 기본값(소켓 1, 코어 1, 메모리 512)이다.
// vcpus가 있으면 그 수만 켜져 있다. 메모리는 `[current=]<MiB>` 꼴이다.
func spec(cfg map[string]string) (vcpu, memoryMB int, err error) {
	n := map[string]int{"sockets": 1, "cores": 1, "vcpus": 0, "memory": 512}
	for key := range n {
		if s, ok := cfg[key]; ok {
			if n[key], err = strconv.Atoi(strings.TrimPrefix(s, "current=")); err != nil {
				return 0, 0, fmt.Errorf("config %s: %w", key, err)
			}
		}
	}
	vcpu = n["sockets"] * n["cores"]
	if n["vcpus"] > 0 {
		vcpu = n["vcpus"]
	}
	return vcpu, n["memory"], nil
}

func mib(n number) int { return int(n) >> 20 }

// text는 Proxmox가 주는 설정 값이다. 설정 파일에서 읽은 값이라 같은 칸이 글자로도, 수로도 온다.
type text string

func (t *text) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, (*string)(t))
	}
	*t = text(b)
	return nil
}

// number는 Proxmox가 주는 수다. 수를 담은 글자로 오기도 해서 둘 다 받는다.
type number float64

func (n *number) UnmarshalJSON(b []byte) error {
	var t text
	if err := t.UnmarshalJSON(b); err != nil {
		return err
	}
	f, err := strconv.ParseFloat(string(t), 64)
	*n = number(f)
	return err
}
