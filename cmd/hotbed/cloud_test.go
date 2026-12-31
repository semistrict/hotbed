package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/cladefsconf"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/gen/hotbed/v1/hotbedv1connect"
	"github.com/semistrict/hotbed/internal/hostunit"
	"github.com/semistrict/hotbed/internal/httpx"
	"github.com/semistrict/hotbed/internal/worker"
)

const fakeVultrKey = "vultr-test-key"

// fakeVultr is Vultr's API as cloud nodes use it: bare-metal plans, their
// stock in each region, and servers made, listed and deleted; it fails
// orders and deletes when told to.
type fakeVultr struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	created []map[string]any            // each POST /v2/bare-metals body
	servers map[string]*fakeVultrServer // by ID; deleted ones are gone
	seq     int
	deletes []string
	// lostAnswer: the next order makes its server but answers 500.
	lostAnswer bool
	// refuseDeletes: deletes answer 500 and delete nothing.
	refuseDeletes bool
}

type fakeVultrServer struct {
	status, label string
	tags          []string
}

func newFakeVultr(t *testing.T) *fakeVultr {
	t.Helper()
	f := &fakeVultr{t: t, servers: map[string]*fakeVultrServer{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// add makes a server as if ordered outside the controller's records.
func (f *fakeVultr) add(label string, tags ...string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("bm-%d", f.seq)
	f.servers[id] = &fakeVultrServer{status: "active", label: label, tags: tags}
	return id
}

func (f *fakeVultr) serve(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	defer func() { _, _ = io.Copy(io.Discard, r.Body) }()
	if r.Header.Get("Authorization") != "Bearer "+fakeVultrKey {
		reply(http.StatusUnauthorized, map[string]any{"error": "Invalid API token.", "status": 401})
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	server := func(id string) map[string]any {
		s := f.servers[id]
		return map[string]any{"id": id, "status": s.status, "power_status": "running", "main_ip": "203.0.113.7", "label": s.label, "tags": s.tags}
	}
	switch p := r.URL.Path; {
	case r.Method == http.MethodGet && p == "/v2/regions":
		reply(http.StatusOK, map[string]any{"regions": []map[string]any{{"id": "ewr", "city": "New Jersey"}, {"id": "ams", "city": "Amsterdam"}}})
	case r.Method == http.MethodGet && p == "/v2/plans-metal":
		reply(http.StatusOK, map[string]any{"plans_metal": []map[string]any{
			{"id": "vbm-6c-32gb-amd", "cpu_model": "EPYC 4245P", "cpu_cores": 6, "cpu_threads": 12, "ram": 32768, "disk": 960, "disk_count": 2, "type": "NVMe", "hourly_cost": 0.41, "locations": []string{"ewr", "ams"}, "deploy_ondemand": true},
			{"id": "vbm-8c-132gb-v2", "cpu_model": "E-2388G", "cpu_cores": 8, "cpu_threads": 16, "ram": 131072, "disk": 1920, "disk_count": 2, "type": "NVMe", "hourly_cost": 0.479, "locations": []string{"ewr", "ams"}, "deploy_ondemand": true},
			{"id": "vbm-24c-256gb-amd", "cpu_model": "EPYC 7443P", "cpu_cores": 24, "cpu_threads": 48, "ram": 262144, "disk": 960, "disk_count": 2, "type": "NVMe", "hourly_cost": 1.023, "locations": []string{"ewr", "ams"}, "deploy_ondemand": true},
		}})
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v2/regions/") && strings.HasSuffix(p, "/availability"):
		stock := map[string][]string{"ewr": {"vbm-6c-32gb-amd", "vbm-8c-132gb-v2"}, "ams": {"vbm-6c-32gb-amd", "vbm-24c-256gb-amd"}}
		region := strings.TrimSuffix(strings.TrimPrefix(p, "/v2/regions/"), "/availability")
		reply(http.StatusOK, map[string]any{"available_plans": stock[region]})
	case r.Method == http.MethodGet && p == "/v2/bare-metals":
		// One server a page, as Vultr's cursor pages them.
		ids := make([]string, 0, len(f.servers))
		for id := range f.servers {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		at := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			at, _ = strconv.Atoi(c)
		}
		page, next := []map[string]any{}, ""
		if at < len(ids) {
			page = append(page, server(ids[at]))
			if at+1 < len(ids) {
				next = strconv.Itoa(at + 1)
			}
		}
		reply(http.StatusOK, map[string]any{"bare_metals": page, "meta": map[string]any{"total": len(ids), "links": map[string]any{"next": next, "prev": ""}}})
	case r.Method == http.MethodPost && p == "/v2/bare-metals":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			reply(http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		f.created = append(f.created, body)
		f.seq++
		id := fmt.Sprintf("bm-%d", f.seq)
		var tags []string
		for _, t := range body["tags"].([]any) {
			tags = append(tags, t.(string))
		}
		f.servers[id] = &fakeVultrServer{status: "pending", label: body["label"].(string), tags: tags}
		if f.lostAnswer {
			f.lostAnswer = false
			reply(http.StatusInternalServerError, map[string]any{"error": "Internal error."})
			return
		}
		reply(http.StatusAccepted, map[string]any{"bare_metal": server(id)})
	case strings.HasPrefix(p, "/v2/bare-metals/"):
		id := strings.TrimPrefix(p, "/v2/bare-metals/")
		_, ok := f.servers[id]
		switch {
		case !ok:
			reply(http.StatusNotFound, map[string]any{"error": "Bare Metal not found."})
		case r.Method == http.MethodDelete && f.refuseDeletes:
			reply(http.StatusInternalServerError, map[string]any{"error": "Internal error."})
		case r.Method == http.MethodDelete:
			delete(f.servers, id)
			f.deletes = append(f.deletes, id)
			w.WriteHeader(http.StatusNoContent)
		default:
			reply(http.StatusMethodNotAllowed, nil)
		}
	default:
		reply(http.StatusNotFound, map[string]any{"error": "no route " + r.Method + " " + p})
	}
}

// activate has the provider finish installing a server.
func (f *fakeVultr) activate(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.servers[id].status = "active"
}

func (f *fakeVultr) set(fn func(f *fakeVultr)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeVultr) lastCreated() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) == 0 {
		f.t.Fatal("no server was made")
	}
	return f.created[len(f.created)-1]
}

func (f *fakeVultr) deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deletes...)
}

// bootScript is the first-boot script of the server last made, checked to be
// valid bash.
func (f *fakeVultr) bootScript() string {
	f.t.Helper()
	raw, err := base64.StdEncoding.DecodeString(f.lastCreated()["user_data"].(string))
	if err != nil {
		f.t.Fatal(err)
	}
	file := filepath.Join(f.t.TempDir(), "boot.sh")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		f.t.Fatal(err)
	}
	if out, err := exec.Command("bash", "-n", file).CombinedOutput(); err != nil {
		f.t.Fatalf("the first-boot script is not valid bash: %v: %s", err, out)
	}
	return string(raw)
}

// bootScriptValue is a base64 variable of the first-boot script: NAME=$(d '...').
func bootScriptValue(t *testing.T, script, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + name + `=\$\(d '([A-Za-z0-9+/=]*)'\)$`).FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("the first-boot script sets no %s", name)
	}
	v, err := base64.StdEncoding.DecodeString(m[1])
	if err != nil {
		t.Fatal(err)
	}
	return string(v)
}

func (c *cluster) tickCloud() {
	c.t.Helper()
	if err := c.harness.DoJSON(c.t.Context(), c.doName, http.MethodPost, "/__test/tick-cloud", map[string]any{}, nil); err != nil {
		c.t.Fatal(err)
	}
}

// cloudBoot is a cloud node's first boot as the controller sees it: its
// reports, and its worker joining with its join token.
type cloudBoot struct {
	c        *cluster
	hostname string
	token    string
}

func (b cloudBoot) report(step, errText, cellRoot string) error {
	return b.send(&pb.ReportCloudBootRequest{Step: step, Error: errText, CellRoot: cellRoot})
}

// send sends req as the boot's ReportCloudBoot, for this boot's host.
func (b cloudBoot) send(req *pb.ReportCloudBootRequest) error {
	conn, err := api.Dial(strings.TrimPrefix(b.c.ctrlSrv.URL, "http://"), api.DefaultPort, http.DefaultClient, api.AuthInterceptor(b.token, "wfirstboot", b.hostname))
	if err != nil {
		return err
	}
	req.Hostname = b.hostname
	_, err = hotbedv1connect.NewCloudServiceClient(conn).ReportCloudBoot(b.c.t.Context(), req)
	return err
}

func (b cloudBoot) takeSecrets() (*pb.CladefsSecrets, error) {
	conn, err := api.Dial(strings.TrimPrefix(b.c.ctrlSrv.URL, "http://"), api.DefaultPort, http.DefaultClient, api.AuthInterceptor(b.token, "wfirstboot", b.hostname))
	if err != nil {
		return nil, err
	}
	return hotbedv1connect.NewCloudServiceClient(conn).TakeCloudBootSecrets(b.c.t.Context(), &pb.TakeCloudBootSecretsRequest{Hostname: b.hostname})
}

// join joins as its worker and beats once, so it is online, and returns a
// heartbeat as that worker reporting activity in flight.
func (b cloudBoot) join() (beat func(*pb.NodeActivity)) {
	beatWith := b.joinAs()
	return func(a *pb.NodeActivity) { beatWith(&pb.HeartbeatRequest{Activity: a}) }
}

// joinAs joins as its worker and beats once, so it is online, and returns a
// heartbeat as that worker sending req (its cluster and resources filled in).
func (b cloudBoot) joinAs() (beat func(req *pb.HeartbeatRequest) *pb.HeartbeatResponse) {
	b.c.t.Helper()
	const nodeID = "wcloudnode1"
	addr := strings.TrimPrefix(b.c.ctrlSrv.URL, "http://")
	joiner, _, err := api.Controller(addr, http.DefaultClient, api.AuthInterceptor(b.token, nodeID, b.hostname))
	if err != nil {
		b.c.t.Fatal(err)
	}
	joined, err := joiner.Join(b.c.t.Context(), &pb.JoinRequest{})
	if err != nil {
		b.c.t.Fatal(err)
	}
	as, _, err := api.Controller(addr, http.DefaultClient, api.AuthInterceptor(joined.WorkerToken, nodeID, b.hostname))
	if err != nil {
		b.c.t.Fatal(err)
	}
	beat = func(req *pb.HeartbeatRequest) *pb.HeartbeatResponse {
		b.c.t.Helper()
		req.ClusterId = joined.ClusterId
		req.Resources = &pb.Resources{Arch: "amd64", Cpus: 12, MemoryBytes: 32 << 30, Os: "linux"}
		resp, err := as.Heartbeat(b.c.t.Context(), req)
		if err != nil {
			b.c.t.Fatal(err)
		}
		return resp
	}
	beat(&pb.HeartbeatRequest{})
	return beat
}

const cloudEnvSecret = "CLADEFSD_BUCKET=s3://cells/prod\nCLADEFSD_TOKEN=1\nAWS_SECRET_ACCESS_KEY=bucket-secret\n"

// setCloudSecrets sets the three secrets cloud nodes are made with.
func (c *cluster) setCloudSecrets() {
	c.t.Helper()
	c.okIn(fakeVultrKey+"\n", nil, "cloud", "set-secret", "vultr", "--file", "-")
	c.okIn(cloudEnvSecret, nil, "cloud", "set-secret", "cladefsd-env", "--file", "-")
	c.okIn("master-key-bytes", nil, "cloud", "set-secret", "cladefs-master-key", "--file", "-")
}

const cloudSystemConfig = `{"system":{
	"cladefsd":{"amd64":{"url":"https://releases.example/cladefsd-linux-amd64","sha256":"1111111111111111111111111111111111111111111111111111111111111111"}},
	"firecracker":{"amd64":{"url":"https://releases.example/firecracker-linux-amd64","sha256":"2222222222222222222222222222222222222222222222222222222222222222"}}}}`

func newCloudCluster(t *testing.T) (*cluster, *fakeVultr) {
	t.Helper()
	vultr := newFakeVultr(t)
	cache, _ := publishBuild(t, 7)
	// The controller reaches Vultr only through a worker (Vultr refuses
	// Cloudflare's network): this one relays to the fake.
	fakeHost := strings.TrimPrefix(vultr.srv.URL, "http://")
	c := newClusterWith(t, clusterOpts{
		server: func(s *testServerConfig) { s.Builds, s.Build = cache, 7 },
		engine: []func(*worker.EngineConfig){func(cfg *worker.EngineConfig) { cfg.RelayHosts = []string{fakeHost} }},
	})
	if err := c.harness.DoJSON(t.Context(), c.doName, http.MethodPost, "/__test/config", map[string]any{"vultrApiBase": vultr.srv.URL}, nil); err != nil {
		t.Fatal(err)
	}
	return c, vultr
}

// A cloud node from create to its server's deletion: the secrets it needs,
// what is in stock, the server ordered with its first-boot script, the
// boot's reports and VM config, the worker joining with the node's own join
// token, and its deletion once it had no work for its idle_destroy_after,
// which retires its node.
func TestCloudNodeLifecycle(t *testing.T) {
	t.Parallel()
	c, vultr := newCloudCluster(t)

	if code, out, stderr := c.hotbed("cloud", "secrets"); code != 0 || out != "vultr                 not set\naws                   not set\ncladefsd-env          not set\ncladefs-master-key    not set\nssh-authorized-keys   not set\ncladefs-peer-ca       not set\ncladefs-peer-cert     not set\ncladefs-peer-key      not set\n" {
		t.Fatalf("cloud secrets: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	if _, e := c.fails("cloud", "create"); e == nil || e.Code != api.CodeNotInitialized || e.Message != "cloud nodes need the secrets vultr, cladefsd-env, cladefs-master-key" {
		t.Fatalf("cloud create with no secrets = %+v, want NOT_INITIALIZED naming all three", e)
	}
	if _, e := c.failsIn("wrong-key\n", "cloud", "set-secret", "vultr", "--file", "-"); e == nil || e.Code != api.CodeNotAuthorized {
		t.Fatalf("set-secret vultr with a key Vultr refuses = %+v, want NOT_AUTHORIZED", e)
	}
	if _, e := c.failsIn("CLADEFSD_BUCKET=s3://cells\n", "cloud", "set-secret", "cladefsd-env", "--file", "-"); e == nil || e.Code != api.CodeInvalidArgs || e.Message != "cladefsd-env sets no CLADEFSD_TOKEN: it is cladefsd's environment file, KEY=VALUE lines" {
		t.Fatalf("set-secret cladefsd-env without CLADEFSD_TOKEN = %+v, want INVALID_ARGS", e)
	}
	if _, e := c.fails("cloud", "set-secret", "gcp", "--value", "x"); e == nil || e.Code != api.CodeInvalidArgs || e.Message != "no cloud secret is called gcp" {
		t.Fatalf("set-secret gcp = %+v, want INVALID_ARGS", e)
	}
	c.setCloudSecrets()
	var secrets pb.ListCloudSecretsResponse
	c.ok(&secrets, "cloud", "secrets")
	for _, s := range secrets.Secrets {
		if !s.Set && slices.Contains([]string{"vultr", "cladefsd-env", "cladefs-master-key"}, s.Name) {
			t.Fatalf("secret %s is not set after set-secret", s.Name)
		}
	}
	if raw, err := json.Marshal(&secrets); err != nil || strings.Contains(string(raw), "bucket-secret") || strings.Contains(string(raw), fakeVultrKey) {
		t.Fatalf("cloud secrets returned a secret's value: %s (%v)", raw, err)
	}

	var offers pb.ListCloudOffersResponse
	c.ok(&offers, "cloud", "offers")
	if offers.DefaultRegions["vultr"] != "ewr" || offers.RegionNames["ewr"] != "New Jersey" || offers.DefaultPlans["ewr"] != "vbm-6c-32gb-amd" || offers.DefaultPlans["ams"] != "vbm-6c-32gb-amd" || len(offers.Offers) != 2 || offers.Offers[1].Plan != "vbm-24c-256gb-amd" || strings.Join(offers.Offers[1].Regions, ",") != "ams" || len(offers.Omitted) != 1 || offers.Omitted[0].Plan != "vbm-8c-132gb-v2" {
		t.Fatalf("cloud offers: %+v", &offers)
	}
	wantEwr := "vbm-6c-32gb-amd         EPYC 4245P      6c/12t  32G     2x960GB NVMe        $0.410/h  ewr  (default)\n\nomitted (cannot be cloud nodes):\n  vbm-8c-132gb-v2         E-2388G         its E-2388G has 39 physical address bits; Firecracker's VMs need 40  (ewr)\n"
	if code, out, stderr := c.hotbed("cloud", "offers", "--region", "ewr"); code != 0 || out != wantEwr {
		t.Fatalf("cloud offers --region ewr: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	if _, e := c.fails("cloud", "create"); e == nil || e.Code != api.CodeNotInitialized || e.Message != "the organization's worker config names no cladefsd for amd64: a cloud node installs the one it names" {
		t.Fatalf("cloud create with no cladefsd configured = %+v, want NOT_INITIALIZED", e)
	}
	c.okIn(cloudSystemConfig, nil, "config", "set")
	if _, e := c.failsIn("not a key\n", "cloud", "set-secret", "ssh-authorized-keys", "--file", "-"); e == nil || e.Code != api.CodeInvalidArgs {
		t.Fatalf("set-secret ssh-authorized-keys with no public key = %+v, want INVALID_ARGS", e)
	}
	const existing = "# preserve this comment\nssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample ramon@mac"
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEB"
	c.okIn(existing+"\n", nil, "cloud", "set-secret", "ssh-authorized-keys", "--file", "-")
	for _, bad := range []string{"not a key", "ssh-ed25519 " + strings.Repeat("A", 68), key + "\n" + key, "restrict " + key} {
		if _, e := c.failsIn(bad, "cloud", "ensure-ssh-key", "--file", "-"); e == nil || e.Code != api.CodeInvalidArgs {
			t.Fatalf("ensure-ssh-key accepted %q: %v", bad, e)
		}
	}
	var result pb.CloudSSHKeyResult
	c.okIn(key+" first\n", &result, "cloud", "ensure-ssh-key", "--file", "-")
	if !result.Added || result.HostKey != "" {
		t.Fatalf("ensure-ssh-key = %v", &result)
	}
	c.okIn(key+" renamed\r\n", &result, "cloud", "ensure-ssh-key", "--file", "-")
	if result.Added {
		t.Fatal("ensure-ssh-key duplicated a key with a different comment")
	}
	if _, e := c.failsIn(key, "cloud", "authorize-ssh", "not-managed", "--file", "-"); e == nil || e.Code != api.CodeNotFound {
		t.Fatalf("authorize-ssh on an unmanaged host = %v", e)
	}
	if _, e := c.fails("cloud", "create", "--plan", "vbm-24c-256gb-amd"); e == nil || e.Code != api.CodeProviderFailed || e.Message != "vultr has no vbm-24c-256gb-amd in stock in ewr" {
		t.Fatalf("cloud create of a plan out of stock in ewr = %+v, want PROVIDER_FAILED", e)
	}
	// In stock, but its CPU boots no Firecracker VM: never offered, and refused.
	if _, e := c.fails("cloud", "create", "--plan", "vbm-8c-132gb-v2"); e == nil || e.Code != api.CodeInvalidArgs || e.Message != "vbm-8c-132gb-v2 can't run a cloud node: its E-2388G has 39 physical address bits; Firecracker's VMs need 40" {
		t.Fatalf("cloud create of a plan whose CPU can't run VMs = %+v, want INVALID_ARGS", e)
	}

	var made pb.CloudNode
	c.ok(&made, "cloud", "create")
	if !regexp.MustCompile(`^vultr-ewr-[0-9a-f]{4}$`).MatchString(made.Hostname) || made.State != pb.CloudNodeState_CLOUD_NODE_STATE_CREATING ||
		made.Plan != "vbm-6c-32gb-amd" || made.Region != "ewr" || made.HourlyUsd != 0.41 || made.IdleDestroyAfter != "30m" || made.Detail != "vultr: pending" {
		t.Fatalf("cloud create made %+v", &made)
	}
	host := made.Hostname
	order := vultr.lastCreated()
	for k, want := range map[string]any{"plan": "vbm-6c-32gb-amd", "region": "ewr", "os_id": float64(2284), "hostname": host, "mdisk_mode": "none", "label": "hotbed " + host} {
		if order[k] != want {
			t.Errorf("the server's order has %s = %v, want %v", k, order[k], want)
		}
	}
	script := vultr.bootScript()
	// A successful join used to tell us nothing about whether machined could
	// import an ext4 tar. Check the actual cloud-init payload sent to Vultr.
	checkCloudExt4Import(t, script)
	// cladefsd owns cells/ and part-cache/ under each [[disks]] root and its
	// ephemeral journal at roots[0]/ephemeral; the first-boot script makes them
	// and boots cladefsd via --config /etc/cladefs/cladefs.toml.
	subdirs := regexp.MustCompile(`for sub in ([^;]+); do`).FindStringSubmatch(script)
	if subdirs == nil {
		t.Fatal("the first-boot script makes no cladefsd directories")
	}
	for _, want := range []string{"cells", "part-cache"} {
		if !slices.Contains(strings.Fields(subdirs[1]), want) {
			t.Errorf("first-boot script does not make %s under each disk (it makes %s)", want, subdirs[1])
		}
	}
	if !strings.Contains(script, `"${roots[0]}/ephemeral"`) {
		t.Error("the first-boot script never makes the ephemeral journal directory")
	}
	if !strings.Contains(script, "ExecStart=/usr/local/bin/machined --socket /run/machined/machined.sock --images /var/lib/machined/images --state /run/machined/state --helper /usr/local/bin/firecracker --cladefs-config /etc/cladefs/cladefs.toml --cgroup-base /sys/fs/cgroup/machined-vms") {
		t.Error("the first-boot script does not launch machined with --cladefs-config /etc/cladefs/cladefs.toml")
	}
	for _, want := range []string{
		"User=root\n",
		"Group=root\n",
		"AmbientCapabilities=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE\n",
		"CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE\n",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the first-boot script's machined.service is missing %q", want)
		}
	}
	if strings.Contains(script, "User=cladefsd") {
		t.Error("the first-boot script must not run machined.service as User=cladefsd (cladefs board 15772 requires euid 0 for per-VM Firecracker jails)")
	}
	if got := bootScriptValue(t, script, "HOST"); got != host {
		t.Errorf("the first-boot script's HOST is %q, want %q", got, host)
	}
	// With keys set, port 22 opens to them, keys only, before anything else.
	if got := bootScriptValue(t, script, "SSH_KEYS"); got != existing+"\n"+key {
		t.Errorf("the first-boot script's SSH_KEYS is %q", got)
	}
	if !strings.Contains(script, "PasswordAuthentication no") || strings.Index(script, `step "opening ssh to its keys"`) > strings.Index(script, `step "installing packages"`) {
		t.Error("the first-boot script does not open ssh, keys only, before its first package")
	}
	// Its worker's state where Firecracker, run as cladefsd, can reach it:
	// not root's home, which is closed to other users.
	if !strings.Contains(script, "worker init \"$CTRL\" --dir /var/lib/hotbed ") || !strings.Contains(script, "worker start --dir /var/lib/hotbed") {
		t.Error("the first-boot script keeps the worker's state in root's home, where Firecracker (as cladefsd) cannot open its files")
	}
	// Vultr's image enables ufw, whose forward policy drops the VMs' traffic.
	if !strings.Contains(script, "ufw --force disable") {
		t.Error("the first-boot script leaves ufw on, which drops every workspace VM's traffic")
	}
	if !strings.Contains(script, "/hotbed.v1.ClusterService/GetBuild") {
		t.Error("the first-boot script does not ask the controller for the build it runs")
	}
	if got := bootScriptValue(t, script, "CLADEFSD_URL"); got != "https://releases.example/cladefsd-linux-amd64" {
		t.Errorf("the first-boot script installs cladefsd from %q", got)
	}
	if tags, _ := order["tags"].([]any); len(tags) != 1 || tags[0] != "hotbed-"+c.id {
		t.Errorf("the server's order is tagged %v, want [hotbed-%s]", order["tags"], c.id)
	}
	// The user data, which the metadata service serves, holds no secret but the join token.
	for _, secret := range []string{cloudEnvSecret, "master-key-bytes", "bucket-secret"} {
		if strings.Contains(script, secret) || strings.Contains(script, base64.StdEncoding.EncodeToString([]byte(secret))) {
			t.Errorf("the first-boot script holds the secret %q", secret)
		}
	}
	if !strings.Contains(script, "TakeCloudBootSecrets") || !strings.Contains(script, "ip daddr 169.254.169.254 drop") {
		t.Error("the first-boot script neither takes its secrets from the controller nor shuts VMs off from the metadata service")
	}
	if !strings.Contains(script, "\nPEER_MESH=0\n") {
		t.Error("the first-boot script joins the cladefs peer mesh with no peer credentials set")
	}
	boot := cloudBoot{c: c, hostname: host, token: bootScriptValue(t, script, "TOKEN")}
	if !strings.HasPrefix(boot.token, "hbj_") {
		t.Fatalf("the first-boot script's token is %q, want a join token", boot.token)
	}

	// The provider installs it; its first boot reports as it goes.
	vultr.activate("bm-1")
	c.tickCloud()
	if code, out, stderr := c.hotbed("cloud", "ls"); code != 0 || out != host+"      booting     vbm-6c-32gb-amd   ewr   $0.410/h  $0.41 so far  203.0.113.7  first boot\n" {
		t.Fatalf("cloud ls once installed: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	if err := boot.report("installing packages", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := (cloudBoot{c: c, hostname: "vultr-ewr-0000", token: boot.token}).report("installing packages", "", ""); err == nil || api.FromConnect(err).Code != api.CodeNotAuthorized {
		t.Fatalf("a report on another node with this node's token = %v, want NOT_AUTHORIZED", err)
	}
	if err := boot.report("configuring the worker", "", "/var/lib/cladefsd/cells/hotbed:/mnt/cladefs0/cladefsd/cells/hotbed"); err != nil {
		t.Fatal(err)
	}
	var cfg pb.GetWorkerConfigResponse
	c.ok(&cfg, "config", "show", host)
	if vm := cfg.GetEffective().GetVm(); !vm.GetEnabled() || vm.GetCellRoot() != "/var/lib/cladefsd/cells/hotbed:/mnt/cladefs0/cladefsd/cells/hotbed" || vm.GetCladefsControlSock() != "/run/machined/machined.sock" {
		t.Fatalf("the cloud node's effective VM config is %+v, want its boot's cell root and machined socket", vm)
	}

	// It installs the build the controller runs as it boots (not as it was
	// ordered: the controller hands out only its current build), asked for
	// with its join token.
	asBoot, _, err := api.Controller(strings.TrimPrefix(c.ctrlSrv.URL, "http://"), http.DefaultClient, api.AuthInterceptor(boot.token, "wfirstboot", host))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := asBoot.GetBuild(t.Context(), &pb.GetBuildRequest{Os: "linux", Arch: "amd64"}); err != nil || b.Path != "/builds/7/hotbed-linux-amd64" {
		t.Fatalf("GetBuild with the first boot's join token = %+v, %v; want build 7's path", b, err)
	}

	taken, err := boot.takeSecrets()
	if err != nil {
		t.Fatal(err)
	}
	if taken.CladefsdEnv != strings.TrimSpace(cloudEnvSecret) || taken.MasterKey != "master-key-bytes" || taken.PeerTls != nil {
		t.Fatalf("the first boot took %+v", taken)
	}

	// Its worker joins with its join token, which then is revoked.
	boot.join()
	if _, err := boot.takeSecrets(); err == nil || api.FromConnect(err).Code != api.CodeNotAuthorized {
		t.Fatalf("taking the secrets once its worker joined = %v, want NOT_AUTHORIZED", err)
	}
	c.tickCloud()
	var ls pb.ListCloudNodesResponse
	c.ok(&ls, "cloud", "ls")
	if len(ls.Nodes) != 1 || ls.Nodes[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_READY || ls.Nodes[0].NodeId != "wcloudnode1" {
		t.Fatalf("cloud ls once its worker joined: %+v", ls.Nodes)
	}
	addr := strings.TrimPrefix(c.ctrlSrv.URL, "http://")
	again, _, err := api.Controller(addr, http.DefaultClient, api.AuthInterceptor(boot.token, "wother", "other"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := again.Join(t.Context(), &pb.JoinRequest{}); err == nil || api.FromConnect(err).Code != api.CodeNotAuthorized {
		t.Fatalf("joining again with a ready cloud node's join token = %v, want NOT_AUTHORIZED", err)
	}

	// 31 minutes with no work: its server is deleted, and once gone its node retired.
	c.clock.advance(31 * time.Minute)
	c.heartbeat() // the worker Vultr is reached through stays online
	c.tickCloud()
	if got := vultr.deleted(); len(got) != 1 || got[0] != "bm-1" {
		t.Fatalf("the provider deleted %v, want bm-1", got)
	}
	c.ok(&ls, "cloud", "ls")
	if len(ls.Nodes) != 1 || ls.Nodes[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_DESTROYING || ls.Nodes[0].Detail != "offline, no work for 30m" {
		t.Fatalf("cloud ls once idle 31m: %+v", ls.Nodes)
	}
	c.tickCloud()
	if code, out, stderr := c.hotbed("cloud", "ls"); code != 0 || out != "(no cloud nodes)\n" {
		t.Fatalf("cloud ls once its server is gone: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	c.ok(&ls, "cloud", "ls", "--all")
	if len(ls.Nodes) != 1 || ls.Nodes[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_DESTROYED || ls.Nodes[0].CostUsd != 0.41 {
		t.Fatalf("cloud ls --all once destroyed: %+v", ls.Nodes)
	}
	var nodes pb.ListNodesResponse
	c.ok(&nodes, "nodes")
	for _, n := range nodes.Nodes {
		if n.Hostname == host {
			t.Fatalf("hotbed nodes still lists %s once its server is gone", host)
		}
	}
	c.ok(&cfg, "config", "show", host)
	if len(cfg.Nodes) != 0 {
		t.Fatalf("config show %s once its server is gone still has its VM config: %+v", host, cfg.Nodes)
	}
}

const (
	testPeerCA   = "-----BEGIN CERTIFICATE-----\nTESTCA\n-----END CERTIFICATE-----"
	testPeerCert = "-----BEGIN CERTIFICATE-----\nTESTPEER\n-----END CERTIFICATE-----"
	testPeerKey  = "-----BEGIN PRIVATE KEY-----\nTESTKEY\n-----END PRIVATE KEY-----"
)

// With the cluster's cladefs peer credentials (all three secrets), a cloud
// node joins the peer mesh: its first boot takes the credentials, opens the
// peer port alone, writes [peers] at its public address, and reports that
// address, which becomes its VM config and, once its worker beats with it,
// every node's cladefs peer.
func TestCloudNodeJoinsCladefsPeerMesh(t *testing.T) {
	t.Parallel()
	c, vultr := newCloudCluster(t)
	c.setCloudSecrets()
	c.okIn(cloudSystemConfig, nil, "config", "set")

	if _, e := c.failsIn("not a key\n", "cloud", "set-secret", "cladefs-peer-key", "--file", "-"); e == nil || e.Code != api.CodeInvalidArgs || e.Message != "cladefs-peer-key is no PEM private key" {
		t.Fatalf("set-secret cladefs-peer-key with no PEM key = %+v, want INVALID_ARGS", e)
	}
	c.okIn(testPeerCA+"\n", nil, "cloud", "set-secret", "cladefs-peer-ca", "--file", "-")
	if _, e := c.fails("cloud", "create"); e == nil || e.Code != api.CodeNotInitialized || e.Message != "the cladefs peer credentials are incomplete: cladefs-peer-cert, cladefs-peer-key are not set" {
		t.Fatalf("cloud create with one of three peer secrets = %+v, want NOT_INITIALIZED", e)
	}
	c.okIn(testPeerCert+"\n", nil, "cloud", "set-secret", "cladefs-peer-cert", "--file", "-")
	c.okIn(testPeerKey+"\n", nil, "cloud", "set-secret", "cladefs-peer-key", "--file", "-")

	var made pb.CloudNode
	c.ok(&made, "cloud", "create")
	script := vultr.bootScript()
	for _, want := range []string{
		"\nPEER_MESH=1\n",
		"\nPEER_PORT=9185\n",
		"\nPEER_TLS_DIR=/etc/cladefs/peer-tls\n",
		`PEER_RULE="tcp dport $PEER_PORT accept"`,
		`${PEER_RULE:+iifname "$PUB" $PEER_RULE}`,
		`"[peers]"`,
		`"site = \"` + hostunit.CladefsSite + `\""`,
		`report "configuring the worker" "" "$(under cells/hotbed)" "$PEER_ADDR" "$PEER_SITE"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the first-boot script lacks %q", want)
		}
	}
	if got := bootScriptValue(t, script, "PEER_SITE"); got != "vultr-"+made.Region {
		t.Errorf("the first-boot script PEER_SITE is %q, want %q", got, "vultr-"+made.Region)
	}
	for _, secret := range []string{"TESTCA", "TESTPEER", "TESTKEY"} {
		if strings.Contains(script, secret) {
			t.Errorf("the first-boot script holds the peer secret %q", secret)
		}
	}
	checkBootPython(t, script)

	boot := cloudBoot{c: c, hostname: made.Hostname, token: bootScriptValue(t, script, "TOKEN")}
	const peerAddr = "203.0.113.7:9185"
	peerSite := "vultr-" + made.Region
	if err := boot.send(&pb.ReportCloudBootRequest{
		Step:            "configuring the worker",
		CellRoot:        "/var/lib/cladefsd/cells/hotbed:/mnt/cladefs0/cladefsd/cells/hotbed",
		CladefsPeerAddr: peerAddr,
		CladefsPeerSite: peerSite,
	}); err != nil {
		t.Fatal(err)
	}
	var cfg pb.GetWorkerConfigResponse
	c.ok(&cfg, "config", "show", made.Hostname)
	if got := cfg.GetEffective().GetVm().GetCladefsPeerAddr(); got != peerAddr {
		t.Errorf("the cloud node's VM config's cladefs_peer_addr is %q, want %q", got, peerAddr)
	}
	if got := cfg.GetEffective().GetVm().GetCladefsPeerSite(); got != peerSite {
		t.Errorf("the cloud node's VM config's cladefs_peer_site is %q, want %q", got, peerSite)
	}

	taken, err := boot.takeSecrets()
	if err != nil {
		t.Fatal(err)
	}
	if tls := taken.GetPeerTls(); tls.GetCaCrt() != testPeerCA || tls.GetPeerCrt() != testPeerCert || tls.GetPeerKey() != testPeerKey {
		t.Fatalf("the first boot took peer credentials %+v", tls)
	}

	beat := boot.joinAs()
	reply := beat(&pb.HeartbeatRequest{CladefsPeerAddr: peerAddr, CladefsPeerSite: peerSite})
	if peers := reply.GetCladefsPeers(); !slices.Contains(peers, peerAddr) {
		t.Fatalf("the heartbeat's cladefs peers %v leave out the cloud node's %s", peers, peerAddr)
	}
	if scoped := reply.GetCladefsScopedPeers(); len(scoped) != 1 || scoped[0].GetAddress() != peerAddr || scoped[0].GetSite() != peerSite {
		t.Fatalf("the heartbeat's scoped peers = %+v, want [{%s %s}]", scoped, peerAddr, peerSite)
	}
}

func checkCloudExt4Import(t *testing.T, script string) {
	t.Helper()
	const dir = "/opt/hotbed/ext4/bin"
	beforeSecrets, _, _ := strings.Cut(script, "call TakeCloudBootSecrets")
	for _, want := range []string{
		"libarchive-dev", "pkg-config", "libblkid-dev", "uuid-dev", "build-essential",
		"/etc/systemd/system/machined.service.d/", "Environment=PATH=" + dir + ":",
	} {
		if !strings.Contains(beforeSecrets, want) {
			t.Errorf("cloud boot lacks %q before retrieving credentials", want)
		}
	}
	_, body, ok := strings.Cut(beforeSecrets, "bash -s -- "+dir+" <<'HOTBED_EXT4'\n")
	installer, _, closed := strings.Cut(body, "\nHOTBED_EXT4\n")
	if !ok || !closed {
		t.Fatal("missing private formatter installer before retrieving credentials")
	}
	// bash -n on the outer cloud-init script treats the heredoc as data.
	cmd := exec.Command("bash", "-n")
	cmd.Stdin = strings.NewReader(installer)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("formatter installer: %v: %s", err, out)
	}
	verify := strings.Index(installer, "sha256sum -c -")
	if !regexp.MustCompile(`(?m)^sha256=[0-9a-f]{64}$`).MatchString(installer) || verify < 0 || verify >= strings.Index(installer, "tar -x") || !strings.Contains(installer, "CONFIG_DLOPEN_LIBARCHIVE") {
		t.Fatal("expected a verified source archive and a libarchive-enabled build")
	}

	// Exercise the rendered probe without downloading or building anything.
	// A successful exit alone is insufficient if the file was never imported.
	_, probe, ok := strings.Cut(installer, "export PATH=\"$dest:$PATH\"\n")
	if !ok {
		t.Fatal("probe does not select the private formatter")
	}
	const tools = `set -euo pipefail
mke2fs() {
  [[ "$1" == -V ]] && return 0
  [[ " $* " == *" -d - "* ]] || exit 2
  tar -xOf - probe > imported
  [[ "$1" != -V && "$mode" != unsupported ]]
}
debugfs() {
  if [[ "$mode" == compatible ]]; then cat imported; fi
}
`
	for _, mode := range []string{"compatible", "unsupported", "empty"} {
		cmd := exec.Command("bash", "-c", tools+probe)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "mode="+mode)
		if out, err := cmd.CombinedOutput(); (err == nil) != (mode == "compatible") {
			t.Errorf("probe with %s formatter: %v: %s", mode, err, out)
		}
	}
}

// checkBootPython compiles the Python the first boot writes cladefs's files
// with (it runs inside the script's single quotes, so one apostrophe ends it).
func checkBootPython(t *testing.T, script string) {
	t.Helper()
	m := regexp.MustCompile(`(?s)python3 -Ic '\n(import grp.*?)\n' "\$\{roots\[@\]\}"`).FindStringSubmatch(script)
	if m == nil {
		t.Fatal("the first-boot script writes cladefs's files with no Python program")
	}
	cmd := exec.Command("python3", "-Ic", "import sys; compile(sys.stdin.read(), 'bootstrap', 'exec')")
	cmd.Stdin = strings.NewReader(m[1])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the first boot's Python does not compile: %v: %s", err, out)
	}
}

// A cloud node's server stays as long as anything runs there, however long
// past its idle_destroy_after, its idle time restarting on every pass, not
// only when new work comes: here a fork and then a background freshen the
// worker reports in flight, which no list of the controller's shows (a node
// once went for "no work for 30m" while it spent 15m provisioning a base
// image). Once nothing runs there, it goes after idle_destroy_after.
func TestCloudNodeStaysWhileWorkRunsOnIt(t *testing.T) {
	t.Parallel()
	c, vultr := newCloudCluster(t)
	c.setCloudSecrets()
	c.okIn(cloudSystemConfig, nil, "config", "set")
	var n pb.CloudNode
	c.ok(&n, "cloud", "create")
	boot := cloudBoot{c: c, hostname: n.Hostname, token: bootScriptValue(t, vultr.bootScript(), "TOKEN")}
	vultr.activate("bm-1")
	c.tickCloud()
	if err := boot.report("configuring the worker", "", "/var/lib/cladefsd/cells/hotbed"); err != nil {
		t.Fatal(err)
	}
	beat := boot.join()
	c.tickCloud()
	var ls pb.ListCloudNodesResponse
	c.ok(&ls, "cloud", "ls")
	if len(ls.Nodes) != 1 || ls.Nodes[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_READY {
		t.Fatalf("cloud ls once joined: %+v", ls.Nodes)
	}
	pass := func(a *pb.NodeActivity) {
		t.Helper()
		c.heartbeat() // the worker Vultr is reached through stays online
		beat(a)
		c.tickCloud()
	}
	for i := range 24 { // 2h, four times its 30m
		c.clock.advance(5 * time.Minute)
		a := &pb.NodeActivity{Forks: 1}
		if i >= 12 {
			a = &pb.NodeActivity{Freshens: 1}
		}
		pass(a)
		if got := vultr.deleted(); len(got) != 0 {
			t.Fatalf("its server was deleted %s in, with %v in flight", time.Duration(i+1)*5*time.Minute, a)
		}
	}
	c.clock.advance(29 * time.Minute)
	pass(nil)
	if got := vultr.deleted(); len(got) != 0 {
		t.Fatalf("its server was deleted 29m after its work ended: %v", got)
	}
	c.clock.advance(2 * time.Minute)
	pass(nil)
	if got := vultr.deleted(); len(got) != 1 || got[0] != "bm-1" {
		t.Fatalf("the provider deleted %v, want bm-1 once idle 31m", got)
	}
	c.ok(&ls, "cloud", "ls")
	if len(ls.Nodes) != 1 || ls.Nodes[0].Detail != "no work for 30m" {
		t.Fatalf("cloud ls once idle 31m: %+v", ls.Nodes)
	}
}

// Destroy deletes a cloud node's server at once, whatever it is doing; a
// first boot that fails says why and keeps its server for a look until its
// idle_destroy_after passes.
func TestCloudNodeDestroyAndFailedBoot(t *testing.T) {
	t.Parallel()
	c, vultr := newCloudCluster(t)
	c.setCloudSecrets()
	c.okIn(cloudSystemConfig, nil, "config", "set")

	var first pb.CloudNode
	c.ok(&first, "cloud", "create")
	if code, out, stderr := c.hotbed("cloud", "destroy", first.Hostname); code != 0 || !strings.HasPrefix(out, first.Hostname+"  destroying  (deleted by ") {
		t.Fatalf("cloud destroy: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	if got := vultr.deleted(); len(got) != 1 || got[0] != "bm-1" {
		t.Fatalf("the provider deleted %v, want bm-1", got)
	}
	c.tickCloud()
	var ls pb.ListCloudNodesResponse
	c.ok(&ls, "cloud", "ls", "--all")
	if len(ls.Nodes) != 1 || ls.Nodes[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_DESTROYED {
		t.Fatalf("cloud ls --all after destroy: %+v", ls.Nodes)
	}

	var second pb.CloudNode
	c.ok(&second, "cloud", "create", "--region", "ams", "--plan", "vbm-24c-256gb-amd", "--idle-destroy-after", "2h")
	boot := cloudBoot{c: c, hostname: second.Hostname, token: bootScriptValue(t, vultr.bootScript(), "TOKEN")}
	if err := boot.report("installing cladefsd and firecracker", "exit 1: sha256sum: WARNING: 1 computed checksum did NOT match", ""); err != nil {
		t.Fatal(err)
	}
	c.ok(&ls, "cloud", "ls")
	if len(ls.Nodes) != 1 || ls.Nodes[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_FAILED ||
		ls.Nodes[0].Detail != "installing cladefsd and firecracker: exit 1: sha256sum: WARNING: 1 computed checksum did NOT match" {
		t.Fatalf("cloud ls after a failed first boot: %+v", ls.Nodes)
	}
	c.clock.advance(time.Hour)
	c.heartbeat() // the worker Vultr is reached through stays online
	c.tickCloud()
	if got := vultr.deleted(); len(got) != 1 {
		t.Fatalf("a failed node's server was deleted within its 2h: %v", got)
	}
	c.clock.advance(61 * time.Minute)
	c.heartbeat() // the worker Vultr is reached through stays online
	c.tickCloud()
	if got := vultr.deleted(); len(got) != 2 || got[1] != "bm-2" {
		t.Fatalf("the provider deleted %v, want bm-2 too once failed for 2h", got)
	}
	c.tickCloud() // its server gone, it is destroyed: no cloud node is up
	if _, e := c.fails("cloud", "rm-secret", "nope"); e == nil || e.Code != api.CodeNotFound {
		t.Fatalf("rm-secret of a secret not set = %+v, want NOT_FOUND", e)
	}
	if code, out, stderr := c.hotbed("cloud", "rm-secret", "vultr"); code != 0 || out != "vultr  removed\n" {
		t.Fatalf("cloud rm-secret vultr: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
}

// No server is left running and forgotten: an order whose answer was lost is
// found by its label, a server of the cluster's no cloud node owns is
// deleted (another cluster's is not), a delete that fails is asked again
// until the server is gone, and the Vultr key cannot change while servers
// it made run.
func TestCloudServersNeverLeftRunning(t *testing.T) {
	t.Parallel()
	c, vultr := newCloudCluster(t)
	c.setCloudSecrets()
	c.okIn(cloudSystemConfig, nil, "config", "set")

	vultr.set(func(f *fakeVultr) { f.lostAnswer = true })
	if _, e := c.fails("cloud", "create"); e == nil || e.Code != api.CodeProviderFailed || !strings.HasPrefix(e.Message, "vultr did not confirm the order: vultr POST /v2/bare-metals: 500") {
		t.Fatalf("cloud create whose answer is lost = %+v, want PROVIDER_FAILED", e)
	}
	var ls pb.ListCloudNodesResponse
	c.ok(&ls, "cloud", "ls")
	if len(ls.Nodes) != 1 || ls.Nodes[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_CREATING || ls.Nodes[0].InstanceId != "" || !strings.HasPrefix(ls.Nodes[0].Detail, "order unconfirmed") {
		t.Fatalf("cloud ls after a lost answer: %+v", ls.Nodes)
	}
	host := ls.Nodes[0].Hostname
	c.tickCloud()
	c.ok(&ls, "cloud", "ls")
	if len(ls.Nodes) != 1 || ls.Nodes[0].InstanceId != "bm-1" || ls.Nodes[0].Detail != "vultr: pending" {
		t.Fatalf("cloud ls once the reconciler looked for its server: %+v", ls.Nodes)
	}

	// A server of this cluster's that no cloud node owns is deleted; another cluster's is not.
	stray := vultr.add("hotbed vultr-ewr-dead", "hotbed-"+c.id)
	foreign := vultr.add("hotbed vultr-ewr-0ther", "hotbed-othercluster")
	c.tickCloud()
	if got := vultr.deleted(); !slices.Equal(got, []string{stray}) {
		t.Fatalf("the sweep deleted %v, want just the stray %s (not %s)", got, stray, foreign)
	}

	if _, e := c.failsIn(fakeVultrKey, "cloud", "set-secret", "vultr", "--file", "-"); e == nil || e.Code != api.CodeConflict {
		t.Fatalf("replacing the Vultr key while a cloud node is up = %+v, want CONFLICT", e)
	}
	if _, e := c.fails("cloud", "rm-secret", "vultr"); e == nil || e.Code != api.CodeConflict {
		t.Fatalf("removing the Vultr key while a cloud node is up = %+v, want CONFLICT", e)
	}

	// Vultr refuses the delete: it is recorded, and asked again until it is gone.
	vultr.set(func(f *fakeVultr) { f.refuseDeletes = true })
	var n pb.CloudNode
	c.ok(&n, "cloud", "destroy", host)
	if n.State != pb.CloudNodeState_CLOUD_NODE_STATE_DESTROYING || !strings.Contains(n.Detail, "asking again") {
		t.Fatalf("cloud destroy when Vultr refuses the delete: %+v", &n)
	}
	if err := c.harness.DoJSON(t.Context(), c.doName, http.MethodPost, "/__test/tick-cloud", map[string]any{}, nil); err == nil {
		t.Fatal("a reconcile whose delete Vultr refused reported no error")
	}
	vultr.set(func(f *fakeVultr) { f.refuseDeletes = false })
	c.tickCloud()
	if got := vultr.deleted(); !slices.Equal(got, []string{stray, "bm-1"}) {
		t.Fatalf("the provider deleted %v, want %s then bm-1", got, stray)
	}
	c.tickCloud()
	if code, out, stderr := c.hotbed("cloud", "ls"); code != 0 || out != "(no cloud nodes)\n" {
		t.Fatalf("cloud ls once its server is gone: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	c.okIn(fakeVultrKey, nil, "cloud", "set-secret", "vultr", "--file", "-")
}

// Vultr refuses the controller's own network, so every call to it goes
// through a worker; with none online, cloud commands say so.
func TestCloudNeedsAWorkerToReachVultr(t *testing.T) {
	t.Parallel()
	c, _ := newCloudCluster(t)
	c.setCloudSecrets()
	c.nodes[0].halt()
	c.clock.advance(api.OnlineWindow + time.Second)
	if _, e := c.fails("cloud", "offers"); e == nil || e.Code != api.CodeProviderFailed || e.Message != "no worker is online to reach Vultr through: Vultr refuses the controller's own network (Cloudflare)" {
		t.Fatalf("cloud offers with no worker online = %+v, want PROVIDER_FAILED", e)
	}
}

// A joined worker gets the cladefs secrets every node's daemon runs with (a
// Mac's daemon asks for them before starting machined): its own cluster's,
// and once they are set; no one else gets them.
func TestJoinedWorkerGetsTheCladefsSecrets(t *testing.T) {
	t.Parallel()
	c, _ := newCloudCluster(t)
	ctx := t.Context()
	addr := strings.TrimPrefix(c.ctrlSrv.URL, "http://")
	peer := httpx.Peer{NodeID: "wmac1", Hostname: "mac"}
	joiner, _, err := api.Controller(addr, peerClient(peer))
	if err != nil {
		t.Fatal(err)
	}
	joined, err := joiner.Join(ctx, &pb.JoinRequest{})
	if err != nil {
		t.Fatal(err)
	}
	mac, _, err := api.Controller(addr, http.DefaultClient, api.AuthInterceptor(joined.WorkerToken, peer.NodeID, peer.Hostname))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mac.GetCladefsSecrets(ctx, &pb.GetCladefsSecretsRequest{ClusterId: c.id}); api.CodeOf(err) != api.CodeNotInitialized ||
		api.FromConnect(err).Message != "this cluster has no cladefs secrets for its nodes' cladefs daemons" {
		t.Fatalf("GetCladefsSecrets before they are set = %v, want NOT_INITIALIZED", err)
	}
	c.setCloudSecrets()
	got, err := mac.GetCladefsSecrets(ctx, &pb.GetCladefsSecretsRequest{ClusterId: c.id})
	if err != nil {
		t.Fatal(err)
	}
	if got.CladefsdEnv != strings.TrimSpace(cloudEnvSecret) || got.MasterKey != "master-key-bytes" {
		t.Fatalf("GetCladefsSecrets = %+v, want the cloud secrets cladefsd-env and cladefs-master-key", got)
	}
	if _, err := mac.GetCladefsSecrets(ctx, &pb.GetCladefsSecretsRequest{ClusterId: "another"}); api.CodeOf(err) != api.CodeClusterMismatch {
		t.Fatalf("GetCladefsSecrets for another cluster = %v, want CLUSTER_MISMATCH", err)
	}
	owner, _, err := api.Controller(addr, http.DefaultClient, api.AuthInterceptor(c.harness.Token(), "", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.GetCladefsSecrets(ctx, &pb.GetCladefsSecretsRequest{ClusterId: c.id}); api.CodeOf(err) != api.CodeNotAuthorized {
		t.Fatalf("GetCladefsSecrets as the cluster's owner = %v, want NOT_AUTHORIZED: they are a worker's", err)
	}
	if _, err := c.asWorker.GetCladefsSecrets(ctx, &pb.GetCladefsSecretsRequest{ClusterId: c.id}); api.CodeOf(err) != api.CodeNotAuthorized {
		t.Fatalf("GetCladefsSecrets named a node's by its headers alone = %v, want NOT_AUTHORIZED: it takes a worker's token", err)
	}
	// A retired node's worker token outlives it; the bucket's keys do not.
	if code, out, stderr := c.hotbed("node", "retire", "mac"); code != 0 || out != "mac  retired\n" {
		t.Fatalf("node retire mac: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	if _, err := mac.GetCladefsSecrets(ctx, &pb.GetCladefsSecretsRequest{ClusterId: c.id}); api.CodeOf(err) != api.CodeNotJoined {
		t.Fatalf("GetCladefsSecrets as a retired node = %v, want NOT_JOINED", err)
	}
}

// Every node's cladefs daemon runs with the cluster's cladefs secrets: a
// heartbeat's reply names their digest (the one internal/cladefsconf makes of
// them, which a Linux worker compares with its daemon's), and a node that
// reports another bucket shows it, in hotbed nodes and node show, until it
// reports the cluster's.
func TestNodesShowWhoseCladefsDaemonIsNotOnTheClustersBucket(t *testing.T) {
	t.Parallel()
	c, _ := newCloudCluster(t)
	ctx := t.Context()
	addr := strings.TrimPrefix(c.ctrlSrv.URL, "http://")
	peer := httpx.Peer{NodeID: "wmac1", Hostname: "mac"}
	joiner, _, err := api.Controller(addr, peerClient(peer))
	if err != nil {
		t.Fatal(err)
	}
	joined, err := joiner.Join(ctx, &pb.JoinRequest{})
	if err != nil {
		t.Fatal(err)
	}
	mac, _, err := api.Controller(addr, http.DefaultClient, api.AuthInterceptor(joined.WorkerToken, peer.NodeID, peer.Hostname))
	if err != nil {
		t.Fatal(err)
	}
	beat := func(store *pb.CladefsStore) *pb.HeartbeatResponse {
		t.Helper()
		res, err := mac.Heartbeat(ctx, &pb.HeartbeatRequest{
			ClusterId: c.id, CladefsStore: store,
			Resources: &pb.Resources{Arch: "arm64", Cpus: 4, MemoryBytes: 8 << 30, Os: "darwin", Runtimes: []string{"vm"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	nodeLine := func() string {
		t.Helper()
		code, out, stderr := c.hotbed("nodes")
		if code != 0 {
			t.Fatalf("nodes: exit %d, %s", code, stderr)
		}
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "mac ") {
				return l
			}
		}
		t.Fatalf("nodes lists no mac:\n%s", out)
		return ""
	}
	private := &pb.CladefsStore{Bucket: "file:///private", SecretsDigest: "00"}

	// With no cladefs secrets, nothing to compare with.
	if got := beat(private).GetCladefsSecretsDigest(); got != "" {
		t.Fatalf("the cladefs secrets' digest before they are set = %q, want none", got)
	}
	if l := nodeLine(); strings.Contains(l, "cladefs") {
		t.Fatalf("nodes, before the cluster has cladefs secrets: %q", l)
	}

	c.setCloudSecrets()
	want, err := (cladefsconf.Secrets{Env: strings.TrimSpace(cloudEnvSecret), MasterKey: []byte("master-key-bytes")}).Store()
	if err != nil {
		t.Fatal(err)
	}
	if got := beat(private).GetCladefsSecretsDigest(); got != want.GetSecretsDigest() {
		t.Fatalf("the cladefs secrets' digest = %q, want internal/cladefsconf's %q", got, want.GetSecretsDigest())
	}
	if l := nodeLine(); l != "mac               arm64   4 cpus  online  not on the cluster's cladefs bucket" {
		t.Fatalf("nodes line for mac = %q", l)
	}
	code, out, stderr := c.hotbed("node", "show", "mac")
	if wantLine := "cladefs bucket file:///private  NOT THE CLUSTER'S: its cladefs daemon keeps its cells in file:///private, not the cluster's s3://cells/prod"; code != 0 || !slices.Contains(strings.Split(out, "\n"), wantLine) {
		t.Fatalf("node show mac: exit %d, stderr %q, stdout:\n%s\nwant the line %q", code, stderr, out, wantLine)
	}
	var shown struct {
		Data struct {
			Node struct {
				CladefsStore struct{ Bucket, Mismatch string } `json:"cladefsStore"`
			} `json:"node"`
		} `json:"data"`
	}
	if code, out, stderr := c.hotbed("node", "show", "mac", "--json"); code != 0 || json.Unmarshal([]byte(out), &shown) != nil || shown.Data.Node.CladefsStore.Bucket != "file:///private" {
		t.Fatalf("node show mac --json: exit %d, stderr %q, stdout %s", code, stderr, out)
	}

	// On the cluster's secrets: nothing to flag.
	beat(&pb.CladefsStore{Bucket: want.GetBucket(), SecretsDigest: want.GetSecretsDigest()})
	if l := nodeLine(); strings.Contains(l, "cladefs") {
		t.Fatalf("nodes, mac on the cluster's secrets: %q", l)
	}
	if code, out, _ := c.hotbed("node", "show", "mac"); code != 0 || !slices.Contains(strings.Split(out, "\n"), "cladefs bucket s3://cells/prod") {
		t.Fatalf("node show mac on the cluster's secrets:\n%s", out)
	}
}

// A cloud node's idle_destroy_after can be changed after creation — while
// creating, booting, ready, or failed — and the reconciler follows the updated
// duration (raising it keeps the server alive, 0 disables auto-delete,
// lowering it below elapsed idle deletes it on the next pass). Updating a
// missing, invalid, or already destroying/destroyed node fails cleanly.
func TestCloudNodeUpdateIdleDestroyAfter(t *testing.T) {
	t.Parallel()
	c, vultr := newCloudCluster(t)
	c.setCloudSecrets()
	c.okIn(cloudSystemConfig, nil, "config", "set")

	if _, e := c.fails("cloud", "update", "vultr-ewr-0000", "--idle-destroy-after", "2h"); e == nil || e.Code != api.CodeNotFound {
		t.Fatalf("cloud update unknown host = %+v, want NOT_FOUND", e)
	}

	var made pb.CloudNode
	c.ok(&made, "cloud", "create")
	host := made.Hostname
	if made.IdleDestroyAfter != "30m" {
		t.Fatalf("initial idle_destroy_after = %q, want 30m", made.IdleDestroyAfter)
	}

	// Missing flag or invalid/empty durations are rejected.
	if _, e := c.fails("cloud", "update", host); e == nil || e.Code != api.CodeInvalidArgs {
		t.Fatalf("cloud update without flags = %+v, want INVALID_ARGS", e)
	}
	if _, e := c.fails("cloud", "update", host, "--idle-destroy-after", ""); e == nil || e.Code != api.CodeInvalidArgs {
		t.Fatalf("cloud update with empty duration = %+v, want INVALID_ARGS", e)
	}
	if _, e := c.fails("cloud", "update", host, "--idle-destroy-after", "forever"); e == nil || e.Code != api.CodeInvalidArgs {
		t.Fatalf("cloud update with invalid duration = %+v, want INVALID_ARGS", e)
	}

	// Allowed while creating; 0m normalizes to "0".
	var updated pb.CloudNode
	c.ok(&updated, "cloud", "update", host, "--idle-destroy-after", "0m")
	if updated.IdleDestroyAfter != "0" {
		t.Fatalf("cloud update 0m = %q, want normalized \"0\"", updated.IdleDestroyAfter)
	}

	// Bring the node up and join it.
	boot := cloudBoot{c: c, hostname: host, token: bootScriptValue(t, vultr.bootScript(), "TOKEN")}
	vultr.activate("bm-1")
	c.tickCloud()
	if err := boot.report("configuring the worker", "", "/var/lib/cladefsd/cells/hotbed"); err != nil {
		t.Fatal(err)
	}
	beat := boot.join()
	c.tickCloud()

	// With idle_destroy_after=0, staying idle for 3 hours does not delete it.
	c.clock.advance(3 * time.Hour)
	c.heartbeat()
	beat(nil)
	c.tickCloud()
	if got := vultr.deleted(); len(got) != 0 {
		t.Fatalf("server with idle_destroy_after=0 was deleted after 3h idle: %v", got)
	}

	// Work resets lastWorkAt; then set idle_destroy_after to 2h.
	c.clock.advance(time.Minute)
	c.heartbeat()
	beat(&pb.NodeActivity{Commands: 1})
	c.tickCloud()

	if code, out, stderr := c.hotbed("cloud", "update", host, "--idle-destroy-after", "2h"); code != 0 || out != host+"  ready  idle-destroy-after=2h\n" {
		t.Fatalf("cloud update 2h: exit %d, stdout %q, stderr %q", code, out, stderr)
	}

	// Idle for 45m: past the original 30m default, but kept because it was raised to 2h.
	c.clock.advance(45 * time.Minute)
	c.heartbeat()
	beat(nil)
	c.tickCloud()
	if got := vultr.deleted(); len(got) != 0 {
		t.Fatalf("server with updated 2h idle time was deleted after 45m: %v", got)
	}

	// Lower to 30m: already idle 45m >= 30m, so the next reconcile deletes it.
	c.ok(&updated, "cloud", "update", host, "--idle-destroy-after", "30m")
	if updated.IdleDestroyAfter != "30m" {
		t.Fatalf("cloud update 30m = %q, want 30m", updated.IdleDestroyAfter)
	}
	c.heartbeat()
	beat(nil)
	c.tickCloud()
	if got := vultr.deleted(); len(got) != 1 || got[0] != "bm-1" {
		t.Fatalf("the provider deleted %v, want bm-1 after lowering idle time to 30m", got)
	}

	// Cannot update once destroying or destroyed.
	if _, e := c.fails("cloud", "update", host, "--idle-destroy-after", "2h"); e == nil || e.Code != api.CodeConflict {
		t.Fatalf("cloud update while destroying = %+v, want CONFLICT", e)
	}
	c.clock.advance(api.OnlineWindow + time.Second)
	c.heartbeat()
	c.tickCloud() // finishes transition to DESTROYED
	if _, e := c.fails("cloud", "update", host, "--idle-destroy-after", "2h"); e == nil || e.Code != api.CodeConflict {
		t.Fatalf("cloud update once destroyed = %+v, want CONFLICT", e)
	}

	// Allowed on a failed node to extend its look window.
	var second pb.CloudNode
	c.ok(&second, "cloud", "create", "--region", "ams", "--plan", "vbm-24c-256gb-amd")
	boot2 := cloudBoot{c: c, hostname: second.Hostname, token: bootScriptValue(t, vultr.bootScript(), "TOKEN")}
	if err := boot2.report("installing packages", "apt failed", ""); err != nil {
		t.Fatal(err)
	}
	c.ok(&updated, "cloud", "update", second.Hostname, "--idle-destroy-after", "2h")
	if updated.IdleDestroyAfter != "2h" {
		t.Fatalf("cloud update failed node = %q, want 2h", updated.IdleDestroyAfter)
	}
	c.clock.advance(45 * time.Minute)
	c.heartbeat()
	c.tickCloud()
	if got := vultr.deleted(); len(got) != 1 {
		t.Fatalf("failed node extended to 2h was deleted after 45m: %v", got)
	}
	c.clock.advance(80 * time.Minute)
	c.heartbeat()
	c.tickCloud()
	if got := vultr.deleted(); len(got) != 2 || got[1] != "bm-2" {
		t.Fatalf("failed node was not deleted after extended 2h window: %v", got)
	}
}
