package proxmox_test

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
)

// pve는 Proxmox 노드 하나의 API를 흉내 낸다. 응답 모양은 Proxmox 소스를 따른다 (qemu-server의 vmstatus·vm_pending·
// snapshot_list, pve-manager의 노드 status, pve-storage의 저장소 status). 설정 파일에서 온 값은 글자로도 섞었다.
type pve struct {
	data   map[string]string // /api2/json/nodes/… 경로 → data JSON
	token  string            // 받아들이는 Authorization 토큰. start가 채운다
	status int               // 0이 아니면 모든 요청에 이 상태로 답한다
	hang   bool              // 요청이 끊길 때까지 답하지 않는다
	down   bool              // 서버를 바로 닫아 연결이 거절된다
}

func (p *pve) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case p.hang:
		<-r.Context().Done()
		return
	case p.status != 0:
		w.WriteHeader(p.status)
		return
	case r.Header.Get("Authorization") != "PVEAPIToken="+p.token:
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	d, ok := p.data[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	fmt.Fprintf(w, `{"data":%s}`, d)
}

// start는 노드마다 따로 뜬 Proxmox를 흉내 내고(노드가 한 클러스터가 아니다), FromEnv가 읽을 환경 변수를 넣는다.
func start(t *testing.T, nodes map[string]*pve) *proxmox.Real {
	t.Helper()
	var urls, tokens []string
	var cert []byte
	for name, p := range nodes {
		p.token = "gsmsv@pve!engine=secret-" + name
		srv := httptest.NewTLSServer(p)
		t.Cleanup(srv.Close)
		if p.down {
			srv.Close()
		}
		urls = append(urls, name+"="+srv.URL)
		tokens = append(tokens, name+"="+p.token)
		cert = srv.Certificate().Raw // 시험 서버는 모두 같은 인증서를 쓴다
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GSMSV_INFRA_PROXMOX_NODES", strings.Join(urls, ","))
	t.Setenv("GSMSV_INFRA_PROXMOX_TOKENS", strings.Join(tokens, ","))
	t.Setenv("GSMSV_INFRA_PROXMOX_STORAGE", "vmdata")
	t.Setenv("GSMSV_INFRA_PROXMOX_CA_FILE", ca)
	c, err := proxmox.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func code(err error) string {
	if err == nil {
		return "<nil>"
	}
	return job.Cause(err).Code
}

func TestRealNodeStatus(t *testing.T) {
	a := &pve{data: map[string]string{
		"/api2/json/nodes/node-a/status": `{"cpu":0.25,"uptime":1209600,"cpuinfo":{"cores":16,"cpus":32,"sockets":2},
			"memory":{"total":137438953472,"used":64424509440,"free":73014444032}}`,
		"/api2/json/nodes/node-a/storage/vmdata/status": `{"total":"1932735283200","used":0,"avail":1932735283200}`,
	}}
	c := start(t, map[string]*pve{"node-a": a, "node-b": {}})
	if got := c.Nodes(); !reflect.DeepEqual(got, []string{"node-a", "node-b"}) {
		t.Errorf("Nodes() = %v", got)
	}
	if got := c.Storage("node-b", "ubuntu-24.04"); got != "vmdata" {
		t.Errorf("Storage() = %q, want vmdata", got)
	}
	got, err := c.NodeStatus(t.Context(), "node-a")
	want := proxmox.NodeStatus{CPUCores: 16, CPUThreads: 32, MemoryMB: 131072, SSDGB: 1800, CPUPercent: 25, MemoryUsedMB: 61440, UptimeSec: 1209600}
	if err != nil || got != want {
		t.Errorf("NodeStatus() = %+v, %v; want %+v", got, err, want)
	}
}

func TestRealVMs(t *testing.T) {
	a := &pve{data: map[string]string{"/api2/json/nodes/node-a/qemu": `[
		{"vmid":201,"name":"vm-b","status":"running","cpus":4,"maxmem":8589934592,"maxdisk":42949672960,"lock":"backup","uptime":30},
		{"vmid":9000,"name":"ubuntu-24.04","status":"stopped","cpus":1,"maxmem":536870912,"maxdisk":4294967296,"template":1},
		{"vmid":105,"name":"VM 105","status":"stopped","cpus":2,"maxmem":2147483648,"maxdisk":0}]`}}
	c := start(t, map[string]*pve{"node-a": a})
	got, err := c.VMs(t.Context(), "node-a")
	ref := func(id int) proxmox.Ref { return proxmox.Ref{Node: "node-a", VMID: id} }
	want := []proxmox.VM{
		{Ref: ref(105), Name: "VM 105", VCPU: 2, MemoryMB: 2048},
		{Ref: ref(201), Name: "vm-b", Running: true, VCPU: 4, MemoryMB: 8192, DiskGB: 40, Lock: "backup"},
		{Ref: ref(9000), Name: "ubuntu-24.04", VCPU: 1, MemoryMB: 512, DiskGB: 4, Template: true},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("VMs() = %+v, %v\nwant %+v", got, err, want)
	}
}

// findNodes는 두 노드에 같은 VM 번호 101이 있는 Proxmox다 (노드끼리 VM 번호가 겹칠 수 있다). 찾는 VM은 node-b에 있다.
func findNodes() (a, b *pve) {
	a = &pve{data: map[string]string{
		"/api2/json/nodes/node-a/qemu": `[{"vmid":101,"name":"vm-other","status":"stopped","cpus":1,"maxmem":536870912,"maxdisk":4294967296}]`,
		// 설정에 사양 키가 없고, 다시 켜지 않아도 되는 키만 바뀌기를 기다린다.
		"/api2/json/nodes/node-a/qemu/101/pending":  `[{"key":"description","value":"old","pending":"new"},{"key":"name","value":"vm-other"}]`,
		"/api2/json/nodes/node-a/qemu/101/snapshot": `[{"name":"current","digest":"z"}]`,
	}}
	b = &pve{data: map[string]string{
		"/api2/json/nodes/node-b/qemu": `[
			{"vmid":101,"name":"vm-target","status":"running","cpus":2,"maxmem":4294967296,"maxdisk":42949672960},
			{"vmid":102,"name":"vm-plain","status":"stopped","cpus":3,"maxmem":2147483648,"maxdisk":21474836480,"lock":"rollback"}]`,
		// 켜진 VM의 코어를 2에서 4로, 메모리를 4096에서 8192로 바꿔 적용을 기다린다. 지금 메모리는 수로, 바꿀 값은 current= 꼴로 온다.
		"/api2/json/nodes/node-b/qemu/101/pending": `[{"key":"cores","value":"2","pending":"4"},
			{"key":"memory","value":4096,"pending":"current=8192"},{"key":"name","value":"vm-target"},
			{"key":"scsi0","value":"vmdata:vm-101-disk-0,size=40G"},{"key":"sockets","value":1},
			{"key":"tags","value":"web;gsmsv-provisioned"}]`,
		"/api2/json/nodes/node-b/qemu/101/snapshot": `[{"name":"snap-1","snaptime":1733500000,"description":""},
			{"name":"current","running":1,"parent":"snap-1","digest":"x"}]`,
		// vcpus 3이 소켓 2 × 코어 4보다 먼저다. 메모리 설정을 지우려고 기다려서 다음에 켜면 기본값 512다.
		"/api2/json/nodes/node-b/qemu/102/pending": `[{"key":"cores","value":"4"},{"key":"memory","value":"2048","delete":1},
			{"key":"sockets","value":"2"},{"key":"tags","value":"web"},{"key":"vcpus","value":"3"}]`,
		"/api2/json/nodes/node-b/qemu/102/snapshot": `[{"name":"current","digest":"y"}]`,
	}}
	return a, b
}

var (
	target = proxmox.VM{
		Ref: proxmox.Ref{Node: "node-b", VMID: 101}, Name: "vm-target", Running: true,
		VCPU: 4, MemoryMB: 8192, DiskGB: 40, Provisioned: true, Pending: true, Snapshots: []string{"snap-1"},
	}
	plain = proxmox.VM{
		Ref: proxmox.Ref{Node: "node-b", VMID: 102}, Name: "vm-plain",
		VCPU: 3, MemoryMB: 512, DiskGB: 20, Lock: "rollback", Pending: true,
	}
	other = proxmox.VM{Ref: proxmox.Ref{Node: "node-a", VMID: 101}, Name: "vm-other", VCPU: 1, MemoryMB: 512, DiskGB: 4}
)

func TestRealFind(t *testing.T) {
	cases := []struct {
		name     string
		vm       string
		a        func(*pve)
		want     proxmox.VM
		wantCode string
	}{
		{name: "found on another node", vm: "vm-target", want: target},
		{name: "vcpus and pending delete", vm: "vm-plain", want: plain},
		{name: "defaults and no restart needed", vm: "vm-other", want: other},
		{name: "every node answered", vm: "vm-missing", wantCode: "RESOURCE_NOT_FOUND"},
		{name: "other node down", vm: "vm-target", a: func(p *pve) { p.down = true }, want: target},
		{name: "other node hangs", vm: "vm-target", a: func(p *pve) { p.hang = true }, want: target},
		{name: "missing with a node down", vm: "vm-missing", a: func(p *pve) { p.down = true }, wantCode: "UPSTREAM_UNAVAILABLE"},
		{name: "missing with a node failing", vm: "vm-missing", a: func(p *pve) { p.status = http.StatusForbidden }, wantCode: "INTERNAL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := findNodes()
			if tc.a != nil {
				tc.a(a)
			}
			c := start(t, map[string]*pve{"node-a": a, "node-b": b})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			got, err := c.Find(ctx, tc.vm)
			if tc.wantCode != "" {
				if code(err) != tc.wantCode {
					t.Fatalf("Find() code %s (%v), want %s", code(err), err, tc.wantCode)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Find() = %+v, %v\nwant %+v", got, err, tc.want)
			}
		})
	}
}

func TestRealErrors(t *testing.T) {
	cases := []struct {
		name string
		p    pve
		node string
		want string
	}{
		{name: "connection refused", p: pve{down: true}, node: "node-a", want: "UPSTREAM_UNAVAILABLE"},
		{name: "proxy cannot reach the API daemon", p: pve{status: 595}, node: "node-a", want: "UPSTREAM_UNAVAILABLE"},
		{name: "service unavailable", p: pve{status: http.StatusServiceUnavailable}, node: "node-a", want: "UPSTREAM_UNAVAILABLE"},
		{name: "error inside Proxmox", p: pve{data: map[string]string{}}, node: "node-a", want: "INTERNAL"},
		{name: "rejected token", p: pve{status: http.StatusUnauthorized}, node: "node-a", want: "INTERNAL"},
		{name: "node not managed", p: pve{}, node: "node-z", want: "RESOURCE_NOT_FOUND"},
		{name: "deadline while waiting", p: pve{hang: true}, node: "node-a", want: "UPSTREAM_TIMEOUT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := start(t, map[string]*pve{"node-a": &tc.p})
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, err := c.VMs(ctx, tc.node)
			if code(err) != tc.want {
				t.Errorf("code %s (%v), want %s", code(err), err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "secret-") {
				t.Errorf("error %q has the token", err)
			}
		})
	}
}

// TestRealVerifiesTLS는 CA 파일이 없으면 시스템 인증서로만 믿어서, 자체 서명 인증서의 Proxmox에 붙지 않는지 본다.
func TestRealVerifiesTLS(t *testing.T) {
	start(t, map[string]*pve{"node-a": {data: map[string]string{"/api2/json/nodes/node-a/qemu": `[]`}}})
	t.Setenv("GSMSV_INFRA_PROXMOX_CA_FILE", "")
	c, err := proxmox.FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.VMs(t.Context(), "node-a"); code(err) != "UPSTREAM_UNAVAILABLE" {
		t.Errorf("code %s (%v), want UPSTREAM_UNAVAILABLE for an untrusted certificate", code(err), err)
	}
}

func TestFromEnv(t *testing.T) {
	const token = "gsmsv@pve!engine=s3cret"
	notPEM := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		env  map[string]string // 기본값에서 바꾸는 변수
	}{
		{name: "no nodes", env: map[string]string{"GSMSV_INFRA_PROXMOX_NODES": ""}},
		{name: "no storage", env: map[string]string{"GSMSV_INFRA_PROXMOX_STORAGE": ""}},
		{name: "http address", env: map[string]string{"GSMSV_INFRA_PROXMOX_NODES": "node-a=http://192.0.2.10:8006"}},
		{name: "address with path", env: map[string]string{"GSMSV_INFRA_PROXMOX_NODES": "node-a=https://192.0.2.10:8006/api2/json"}},
		{name: "node listed twice", env: map[string]string{"GSMSV_INFRA_PROXMOX_NODES": "node-a=https://192.0.2.10:8006,node-a=https://192.0.2.11:8006"}},
		{name: "item without name", env: map[string]string{"GSMSV_INFRA_PROXMOX_TOKENS": "node-a=" + token + ",=s3cret"}},
		{name: "node without token", env: map[string]string{"GSMSV_INFRA_PROXMOX_NODES": "node-a=https://192.0.2.10:8006,node-b=https://192.0.2.11:8006"}},
		{name: "token without id", env: map[string]string{"GSMSV_INFRA_PROXMOX_TOKENS": "node-a=root@pam=s3cret"}},
		{name: "token without secret", env: map[string]string{"GSMSV_INFRA_PROXMOX_TOKENS": "node-a=gsmsv@pve!engine="}},
		{name: "token for unknown node", env: map[string]string{"GSMSV_INFRA_PROXMOX_TOKENS": "node-a=" + token + ",node-z=" + token}},
		{name: "CA file not PEM", env: map[string]string{"GSMSV_INFRA_PROXMOX_CA_FILE": notPEM}},
		{name: "CA file missing", env: map[string]string{"GSMSV_INFRA_PROXMOX_CA_FILE": filepath.Join(t.TempDir(), "none.pem")}},
	}
	set := func(env map[string]string) {
		for k, v := range map[string]string{
			"GSMSV_INFRA_PROXMOX_NODES":   "node-a=https://192.0.2.10:8006",
			"GSMSV_INFRA_PROXMOX_TOKENS":  "node-a=" + token,
			"GSMSV_INFRA_PROXMOX_STORAGE": "vmdata",
			"GSMSV_INFRA_PROXMOX_CA_FILE": "",
		} {
			if o, ok := env[k]; ok {
				v = o
			}
			t.Setenv(k, v)
		}
	}
	set(nil)
	if _, err := proxmox.FromEnv(); err != nil {
		t.Fatalf("valid env: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set(tc.env)
			_, err := proxmox.FromEnv()
			if err == nil {
				t.Fatal("FromEnv() succeeded, want an error")
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error %q has the token secret", err)
			}
			if errors.As(err, new(*job.Error)) {
				t.Errorf("error %q is a job error, want a plain start-up error", err)
			}
		})
	}
}
