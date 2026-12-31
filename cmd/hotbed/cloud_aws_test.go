package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

const (
	fakeAwsKeyID  = "AKIAFAKEHOTBED"
	fakeAwsSecret = "AWS_ACCESS_KEY_ID=" + fakeAwsKeyID + "\nAWS_SECRET_ACCESS_KEY=aws-test-key\n"
)

// fakeAWS is AWS as cloud nodes use it: EC2's Query protocol in each region,
// and the Pricing and Service Quotas calls. Its answers are shaped as the
// real ones were on 2026-12-25. An instance's life is EC2's: pending,
// running, shutting-down, terminated.
type fakeAWS struct {
	t   *testing.T
	srv *httptest.Server

	mu        sync.Mutex
	instances map[string]*fakeEC2 // by ID, terminated ones too
	orders    []url.Values        // each RunInstances that made one
	terminate []string            // each TerminateInstances, as region/ID
	unknown   []string            // calls it does not know
	// lostAnswers: this many next orders are carried out but answer 500.
	lostAnswers int
	// refuseTerminate: TerminateInstances answer 500 and end nothing.
	refuseTerminate bool
	// noOrders: the key's policy allows no RunInstances.
	noOrders bool
	// noCapacity: EC2 has no such server free.
	noCapacity bool
	// unlisted: DescribeInstances leaves out what was just made.
	unlisted bool
	// onPrices, set, is called once, as the next prices are asked for.
	onPrices func()
	// down: the regions whose DescribeInstances fail.
	down map[string]bool
	// noNetwork: the regions with no default VPC.
	noNetwork map[string]bool
}

type fakeEC2 struct {
	id, region, state, token, plan string
	tags                           map[string]string
}

type fakeAwsPlan struct {
	name           string
	cores, threads int
	ramMiB         int
	disks, diskGB  int
	usd            string
}

var fakeAwsPlans = []fakeAwsPlan{
	{"r8id.2xlarge", 4, 8, 65536, 1, 474, "0.6652800000"},
	{"r8id.4xlarge", 8, 16, 131072, 1, 950, "1.3305600000"},
	{"r8id.8xlarge", 16, 32, 262144, 1, 1900, "2.6611200000"},
	{"c8id.metal-48xl", 96, 192, 393216, 3, 3800, "10.6444800000"},
	{"r8id.metal-48xl", 96, 192, 1572864, 3, 3800, "15.9667200000"},
}

// The account's vCPU limit in each region.
var fakeAwsLimits = map[string]int{"us-east-1": 260, "us-east-2": 64, "us-west-2": 64}

func newFakeAWS(t *testing.T) *fakeAWS {
	t.Helper()
	f := &fakeAWS{t: t, instances: map[string]*fakeEC2{}, noNetwork: map[string]bool{"us-east-1": true}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(func() {
		f.srv.Close()
		if len(f.unknown) > 0 {
			t.Errorf("the controller made AWS calls the fake does not know: %v", f.unknown)
		}
	})
	return f
}

func (f *fakeAWS) set(fn func(f *fakeAWS)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// add makes an instance as if ordered outside the controller's records.
func (f *fakeAWS) add(region, label, cluster string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.launch(region, "r8id.2xlarge", "", map[string]string{"Name": label, "hotbed": cluster}).id
}

func (f *fakeAWS) launch(region, plan, token string, tags map[string]string) *fakeEC2 {
	id := fmt.Sprintf("i-%d", len(f.instances)+1)
	f.instances[id] = &fakeEC2{id: id, region: region, state: "pending", token: token, plan: plan, tags: tags}
	return f.instances[id]
}

// to puts an instance in a state, as EC2 does in time.
func (f *fakeAWS) to(id, state string) {
	f.set(func(f *fakeAWS) { f.instances[id].state = state })
}

// alive is every instance that costs money, or is about to.
func (f *fakeAWS) alive() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id, i := range f.instances {
		if i.state == "pending" || i.state == "running" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func (f *fakeAWS) terminated() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.terminate)
}

func (f *fakeAWS) lastOrder() url.Values {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.orders) == 0 {
		f.t.Fatal("no instance was made")
	}
	return f.orders[len(f.orders)-1]
}

// bootScript is the first-boot script of the instance last made, unpacked as
// cloud-init does and checked to be valid bash.
func (f *fakeAWS) bootScript() string {
	f.t.Helper()
	raw, err := base64.StdEncoding.DecodeString(f.lastOrder().Get("UserData"))
	if err != nil {
		f.t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		f.t.Fatal(err)
	}
	script, err := io.ReadAll(zr)
	if err != nil {
		f.t.Fatal(err)
	}
	file := filepath.Join(f.t.TempDir(), "boot.sh")
	if err := os.WriteFile(file, script, 0o600); err != nil {
		f.t.Fatal(err)
	}
	if out, err := exec.Command("bash", "-n", file).CombinedOutput(); err != nil {
		f.t.Fatalf("the first-boot script is not valid bash: %v: %s", err, out)
	}
	return string(script)
}

var sigV4 = regexp.MustCompile(`^AWS4-HMAC-SHA256 Credential=([^/]+)/\d{8}/([^/]+)/([^/]+)/aws4_request, ?SignedHeaders=[^,]*host[^,]*, ?Signature=[0-9a-f]{64}$`)

func (f *fakeAWS) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	// /SERVICE/REGION/
	at := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(at) != 2 || r.Method != http.MethodPost {
		http.Error(w, "no route", http.StatusNotFound)
		return
	}
	service, region := at[0], at[1]
	sig := sigV4.FindStringSubmatch(r.Header.Get("Authorization"))
	signedFor := map[string]string{"ec2": "ec2", "api.pricing": "pricing", "servicequotas": "servicequotas"}[service]
	authorized := sig != nil && sig[1] == fakeAwsKeyID && sig[2] == region && sig[3] == signedFor
	if authorized && service == "api.pricing" {
		f.mu.Lock()
		hook := f.onPrices
		f.onPrices = nil
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if service == "ec2" {
		form, err := url.ParseQuery(string(body))
		if err != nil {
			f.t.Errorf("an EC2 call's body is no form: %v", err)
		}
		if !authorized {
			ec2Error(w, http.StatusUnauthorized, "AuthFailure", "AWS was not able to validate the provided access credentials")
			return
		}
		f.ec2(w, region, form)
		return
	}
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	if !authorized {
		reply(http.StatusBadRequest, map[string]any{"__type": "UnrecognizedClientException", "message": "The security token included in the request is invalid."})
		return
	}
	switch target := r.Header.Get("X-Amz-Target"); target {
	case "AWSPriceListService.GetProducts":
		reply(http.StatusOK, f.prices(body))
	case "ServiceQuotasV20190624.GetServiceQuota":
		if region == "us-west-2" { // one that never had a limit of its own
			reply(http.StatusBadRequest, map[string]any{"__type": "NoSuchResourceException", "Message": "The request failed because the specified quota does not exist."})
			return
		}
		reply(http.StatusOK, map[string]any{"Quota": map[string]any{"QuotaCode": "L-1216C47A", "Value": fakeAwsLimits[region]}})
	case "ServiceQuotasV20190624.GetAWSDefaultServiceQuota":
		reply(http.StatusOK, map[string]any{"Quota": map[string]any{"QuotaCode": "L-1216C47A", "Value": fakeAwsLimits[region]}})
	default:
		f.unknown = append(f.unknown, target)
		reply(http.StatusBadRequest, map[string]any{"__type": "UnknownOperationException"})
	}
}

// prices answers GetProducts one plan a page, each product a JSON string.
func (f *fakeAWS) prices(body []byte) map[string]any {
	var in struct {
		Filters   []struct{ Type, Field, Value string }
		NextToken string
	}
	if err := json.Unmarshal(body, &in); err != nil {
		f.t.Errorf("GetProducts: %v", err)
	}
	filter := map[string][]string{}
	for _, x := range in.Filters {
		filter[x.Field] = strings.Split(x.Value, ",")
	}
	page, _ := strconv.Atoi(in.NextToken)
	list := []string{}
	p := fakeAwsPlans[page]
	for _, region := range filter["regionCode"] {
		if !slices.Contains(filter["instanceType"], p.name) {
			continue
		}
		raw, _ := json.Marshal(map[string]any{
			"product": map[string]any{"attributes": map[string]string{"instanceType": p.name, "regionCode": region, "physicalProcessor": "Intel Xeon Scalable (Granite Rapids)"}},
			"terms": map[string]any{"OnDemand": map[string]any{"T": map[string]any{"priceDimensions": map[string]any{
				"D": map[string]any{"unit": "Hrs", "pricePerUnit": map[string]string{"USD": p.usd}},
			}}}},
		})
		list = append(list, string(raw))
	}
	out := map[string]any{"FormatVersion": "aws_v1", "PriceList": list}
	if page+1 < len(fakeAwsPlans) {
		out["NextToken"] = strconv.Itoa(page + 1)
	}
	return out
}

func ec2Error(w http.ResponseWriter, status int, code, message string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<Response><Errors><Error><Code>%s</Code><Message>%s</Message></Error></Errors><RequestID>req-1</RequestID></Response>`, code, message)
}

func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (f *fakeAWS) ec2(w http.ResponseWriter, region string, form url.Values) {
	action := form.Get("Action")
	answer := func(inner string) {
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<%sResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-1</requestId>%s</%sResponse>`, action, inner, action)
	}
	next := func(page, total int) string {
		if page+1 < total {
			return fmt.Sprintf("<nextToken>%d</nextToken>", page+1)
		}
		return ""
	}
	page, _ := strconv.Atoi(form.Get("NextToken"))
	switch action {
	case "DescribeInstanceTypes":
		// One type a page: EC2 pages as it likes.
		p := fakeAwsPlans[page]
		metal := strings.Contains(p.name, "metal")
		feature := "<supportedFeatures><item>nested-virtualization</item></supportedFeatures>"
		if metal {
			feature = ""
		}
		answer(fmt.Sprintf(`<instanceTypeSet><item><instanceType>%s</instanceType><bareMetal>%t</bareMetal><processorInfo>%s</processorInfo><vCpuInfo><defaultVCpus>%d</defaultVCpus><defaultCores>%d</defaultCores></vCpuInfo><memoryInfo><sizeInMiB>%d</sizeInMiB></memoryInfo><instanceStorageInfo><disks><item><sizeInGB>%d</sizeInGB><count>%d</count><type>ssd</type></item></disks></instanceStorageInfo></item></instanceTypeSet>%s`,
			p.name, metal, feature, p.threads, p.cores, p.ramMiB, p.diskGB, p.disks, next(page, len(fakeAwsPlans))))
	case "DescribeVpcs":
		if f.noNetwork[region] {
			answer("<vpcSet/>")
			return
		}
		answer("<vpcSet><item><vpcId>vpc-1</vpcId><isDefault>true</isDefault></item></vpcSet>")
	case "RunInstances":
		f.runInstances(w, region, form, answer)
	case "DescribeInstances":
		want := form.Get("Filter.1.Value.1")
		has := map[string]func(*fakeEC2) string{
			"tag:hotbed":   func(i *fakeEC2) string { return i.tags["hotbed"] },
			"client-token": func(i *fakeEC2) string { return i.token },
		}[form.Get("Filter.1.Name")]
		if has == nil || want == "" {
			f.t.Errorf("DescribeInstances asks for more than the cluster's: %v", form)
			return
		}
		if f.down[region] {
			ec2Error(w, http.StatusServiceUnavailable, "Unavailable", "The service is unavailable")
			return
		}
		var found []*fakeEC2
		for _, i := range f.instances {
			if i.region == region && has(i) == want && !f.unlisted {
				found = append(found, i)
			}
		}
		slices.SortFunc(found, func(a, b *fakeEC2) int { return strings.Compare(a.id, b.id) })
		if page >= len(found) {
			answer("<reservationSet/>")
			return
		}
		answer("<reservationSet><item><instancesSet>" + instanceXML(found[page]) + "</instancesSet></item></reservationSet>" + next(page, len(found)))
	case "TerminateInstances":
		i := f.instances[form.Get("InstanceId.1")]
		if f.refuseTerminate {
			ec2Error(w, http.StatusInternalServerError, "InternalError", "An internal error has occurred")
			return
		}
		if i == nil || i.region != region {
			ec2Error(w, http.StatusBadRequest, "InvalidInstanceID.NotFound", "The instance ID does not exist")
			return
		}
		f.terminate = append(f.terminate, region+"/"+i.id)
		if i.state != "terminated" {
			i.state = "shutting-down"
		}
		answer("<instancesSet/>")
	default:
		f.unknown = append(f.unknown, action)
		ec2Error(w, http.StatusBadRequest, "InvalidAction", "The action "+action+" is not valid")
	}
}

func instanceXML(i *fakeEC2) string {
	ip := ""
	if i.state == "running" {
		ip = "<ipAddress>203.0.113.9</ipAddress>"
	}
	tags := ""
	for _, k := range []string{"hotbed", "Name"} {
		tags += fmt.Sprintf("<item><key>%s</key><value>%s</value></item>", k, xmlText(i.tags[k]))
	}
	return fmt.Sprintf(`<item><instanceId>%s</instanceId><instanceState><code>0</code><name>%s</name></instanceState><clientToken>%s</clientToken>%s<tagSet>%s</tagSet></item>`, i.id, i.state, i.token, ip, tags)
}

func (f *fakeAWS) runInstances(w http.ResponseWriter, region string, form url.Values, answer func(string)) {
	tags := map[string]string{}
	for i := 1; form.Has(fmt.Sprintf("TagSpecification.1.Tag.%d.Key", i)); i++ {
		tags[form.Get(fmt.Sprintf("TagSpecification.1.Tag.%d.Key", i))] = form.Get(fmt.Sprintf("TagSpecification.1.Tag.%d.Value", i))
	}
	at := slices.IndexFunc(fakeAwsPlans, func(p fakeAwsPlan) bool { return p.name == form.Get("InstanceType") })
	// What the key's policy allows (scripts/setup-aws-cloud.sh).
	if f.noOrders || at < 0 || !strings.HasPrefix(tags["hotbed"], "hotbed-") {
		ec2Error(w, http.StatusForbidden, "UnauthorizedOperation", "You are not authorized to perform this operation.")
		return
	}
	if raw, err := base64.StdEncoding.DecodeString(form.Get("UserData")); err != nil || len(raw) > 16384 {
		ec2Error(w, http.StatusBadRequest, "InvalidParameterValue", "User data is limited to 16384 bytes")
		return
	}
	if f.noNetwork[region] {
		ec2Error(w, http.StatusBadRequest, "VPCIdNotSpecified", "No default VPC for this user")
		return
	}
	if form.Get("DryRun") == "true" {
		ec2Error(w, http.StatusPreconditionFailed, "DryRunOperation", "Request would have succeeded, but DryRun flag is set.")
		return
	}
	if f.noCapacity {
		ec2Error(w, http.StatusInternalServerError, "InsufficientInstanceCapacity", "We currently do not have sufficient capacity.")
		return
	}
	token := form.Get("ClientToken")
	var made *fakeEC2
	for _, i := range f.instances {
		if token != "" && i.token == token {
			made = i
		}
	}
	if made == nil {
		made = f.launch(region, form.Get("InstanceType"), token, tags)
		f.orders = append(f.orders, form)
	}
	if f.lostAnswers > 0 {
		f.lostAnswers--
		ec2Error(w, http.StatusInternalServerError, "InternalError", "An internal error has occurred")
		return
	}
	answer("<instancesSet>" + instanceXML(made) + "</instancesSet>")
}

// newAWSCluster is a cluster with its AWS key and cladefs secrets set, and
// no Vultr key.
func newAWSCluster(t *testing.T) (*cluster, *fakeAWS) {
	t.Helper()
	aws := newFakeAWS(t)
	cache, _ := publishBuild(t, 7)
	c := newClusterWith(t, clusterOpts{server: func(s *testServerConfig) { s.Builds, s.Build = cache, 7 }})
	if err := c.harness.DoJSON(t.Context(), c.doName, http.MethodPost, "/__test/config", map[string]any{"awsApiBase": aws.srv.URL}, nil); err != nil {
		t.Fatal(err)
	}
	c.okIn(fakeAwsSecret, nil, "cloud", "set-secret", "aws", "--file", "-")
	c.okIn(cloudEnvSecret, nil, "cloud", "set-secret", "cladefsd-env", "--file", "-")
	c.okIn("master-key-bytes", nil, "cloud", "set-secret", "cladefs-master-key", "--file", "-")
	c.okIn(cloudSystemConfig, nil, "config", "set")
	return c, aws
}

func (c *cluster) cloudNodes(args ...string) []*pb.CloudNode {
	c.t.Helper()
	var ls pb.ListCloudNodesResponse
	c.ok(&ls, append([]string{"cloud", "ls"}, args...)...)
	return ls.Nodes
}

// createAWS makes an AWS node, checking its server is the instance last made.
func (c *cluster) createAWS(args ...string) *pb.CloudNode {
	c.t.Helper()
	var n pb.CloudNode
	c.ok(&n, append([]string{"cloud", "create", "--provider", "aws"}, args...)...)
	return &n
}

// bringUp has n's instance start and its worker join, and returns its
// heartbeat.
func (c *cluster) bringUp(aws *fakeAWS, n *pb.CloudNode) (beat func(*pb.NodeActivity)) {
	c.t.Helper()
	boot := cloudBoot{c: c, hostname: n.Hostname, token: bootScriptValue(c.t, aws.bootScript(), "TOKEN")}
	aws.to(n.InstanceId, "running")
	c.tickCloud()
	if err := boot.report("configuring the worker", "", "/mnt/cladefs0/cladefsd/cells/hotbed"); err != nil {
		c.t.Fatal(err)
	}
	beat = boot.join()
	c.tickCloud()
	if got := c.cloudNodes(); len(got) != 1 || got[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_READY {
		c.t.Fatalf("cloud ls once its worker joined: %+v", got)
	}
	return beat
}

// An AWS node from its order to its deletion for want of work.
func TestAWSCloudNodeLifecycle(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)

	// Every plan in every region, and why one can't be had.
	want := "r8id.2xlarge            Granite Rapids  4c/8t  64G     1x474GB NVMe        $0.665/h  us-east-2  (default)\n" +
		"r8id.4xlarge            Granite Rapids  8c/16t  128G    1x950GB NVMe        $1.331/h  us-east-2\n" +
		"r8id.8xlarge            Granite Rapids  16c/32t  256G    1x1900GB NVMe       $2.661/h  us-east-2\n" +
		"\nomitted (cannot be cloud nodes):\n" +
		"  c8id.metal-48xl         Granite Rapids  it has 192 vCPUs, and the account may run 64 there  (us-east-2)\n" +
		"  r8id.metal-48xl         Granite Rapids  it has 192 vCPUs, and the account may run 64 there  (us-east-2)\n"
	if code, out, stderr := c.hotbed("cloud", "offers", "--provider", "aws", "--region", "us-east-2"); code != 0 || out != want {
		t.Fatalf("cloud offers: exit %d, stdout\n%s\nwant\n%s\nstderr %q", code, out, want, stderr)
	}
	aws.set(func(f *fakeAWS) { f.noNetwork = nil })
	var offers pb.ListCloudOffersResponse
	c.ok(&offers, "cloud", "offers") // the one provider whose secret is set
	if len(offers.DefaultRegions) != 1 || offers.DefaultRegions["aws"] != "us-east-2" || offers.RegionNames["us-east-2"] != "Ohio" || len(offers.Offers) != 5 {
		t.Fatalf("cloud offers: %+v", &offers)
	}
	for _, o := range offers.Offers {
		regions := "us-east-1,us-east-2,us-west-2"
		if strings.Contains(o.Plan, "metal") {
			regions = "us-east-1"
		}
		if o.Provider != "aws" || strings.Join(o.Regions, ",") != regions {
			t.Errorf("%s is offered by %s in %v, want aws in %s", o.Plan, o.Provider, o.Regions, regions)
		}
	}

	n := c.createAWS()
	if !regexp.MustCompile(`^aws-us-east-2-[0-9a-f]{4}$`).MatchString(n.Hostname) || n.Provider != "aws" || n.Plan != "r8id.2xlarge" ||
		n.HourlyUsd != 0.66528 || !n.Reserved || n.IdleDestroyAfter != "30m" || n.Detail != "aws: pending" || n.InstanceId != "i-1" {
		t.Fatalf("cloud create made %+v", n)
	}
	if got := n.GetDeleteAt() - n.Created.At; got != (4 * time.Hour).Milliseconds() {
		t.Fatalf("it is deleted %dms after its order, want 4h", got)
	}
	order := aws.lastOrder()
	for k, want := range map[string]string{
		"ImageId":                                      "resolve:ssm:/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id",
		"MinCount":                                     "1",
		"MaxCount":                                     "1",
		"InstanceInitiatedShutdownBehavior":            "terminate",
		"CpuOptions.NestedVirtualization":              "enabled",
		"MetadataOptions.HttpTokens":                   "required",
		"BlockDeviceMapping.1.DeviceName":              "/dev/sda1",
		"TagSpecification.1.Tag.1.Value":               "hotbed " + n.Hostname,
		"TagSpecification.1.Tag.2.Value":               "hotbed-" + c.id,
		"TagSpecification.2.ResourceType":              "volume",
		"BlockDeviceMapping.1.Ebs.DeleteOnTermination": "true",
	} {
		if got := order.Get(k); got != want {
			t.Errorf("the order has %s = %q, want %q", k, got, want)
		}
	}

	script := aws.bootScript()
	checkBootPython(t, script)
	checkCloudExt4Import(t, script)
	if got := bootScriptValue(t, script, "HOST"); got != n.Hostname {
		t.Errorf("the first-boot script's HOST is %q, want %q", got, n.Hostname)
	}
	for _, want := range []string{
		"python3 linux-aws\n", // its kernel
		"\nroots=()\n",        // no cells on the small root disk
		"\nPEER_MESH=0\n",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the first-boot script lacks %q", want)
		}
	}
	// Its worker joins under its host's name, and EC2 names a host by its address.
	if at := strings.Index(script, "\nhostnamectl set-hostname \"$HOST\"\n"); at < 0 || at > strings.Index(script, "hotbed worker init") {
		t.Error("the first-boot script does not name its host before its worker joins")
	}
	// Its own timer, for when the controller can't delete it: 10m past its
	// lifetime, set before anything that may fail.
	timer := "\nOnCalendar=" + time.UnixMilli(n.GetDeleteAt()).Add(10*time.Minute).UTC().Format("2006-01-02 15:04:05") + " UTC\n"
	if at := strings.Index(script, timer); at < 0 || at > strings.Index(script, `step "installing packages"`) {
		t.Errorf("the first-boot script does not first set a timer with %q", timer)
	}

	// systemd never fires a timer first started past its time.
	if overdue := fmt.Sprintf("[[ $(date +%%s) -lt %d ]] || { systemctl poweroff; exit 1; }\n", time.UnixMilli(n.GetDeleteAt()).Add(10*time.Minute).Unix()); !strings.Contains(script, overdue) {
		t.Errorf("the first-boot script does not power off when it runs past its lifetime: want %q", overdue)
	}

	beat := c.bringUp(aws, n)
	line := regexp.MustCompile(`(?m)^` + n.Hostname + `  ready       r8id\.2xlarge      us-east-2  \$0\.665/h  \$0\.\d\d so far  203\.0\.113\.9  reserved  deleted by .+$`)
	if code, out, stderr := c.hotbed("cloud", "ls"); code != 0 || !line.MatchString(out) {
		t.Fatalf("cloud ls once up: exit %d, stdout %q, stderr %q", code, out, stderr)
	}

	// Its workspaces have /dev/kvm: what it is rented for.
	if code, out, stderr := c.hotbed("config", "show", n.Hostname, "--json"); code != 0 || !regexp.MustCompile(`"nestedKvm":\s*true`).MatchString(out) {
		t.Fatalf("config show of an AWS node: exit %d, want nestedKvm in %s, stderr %q", code, out, stderr)
	}

	// It takes no run that does not name it.
	var nodes pb.ListNodesResponse
	c.ok(&nodes, "nodes")
	var reserved []string
	for _, x := range nodes.Nodes {
		if x.Reserved {
			reserved = append(reserved, x.Hostname)
		}
	}
	if len(nodes.Nodes) != 2 || !slices.Equal(reserved, []string{n.Hostname}) {
		t.Fatalf("hotbed nodes shows as reserved %v of %d nodes, want just %s", reserved, len(nodes.Nodes), n.Hostname)
	}

	// 31 minutes with no work: deleted, and once terminated its node retired.
	c.clock.advance(31 * time.Minute)
	c.heartbeat()
	beat(nil)
	c.tickCloud()
	if got := aws.terminated(); !slices.Equal(got, []string{"us-east-2/i-1"}) {
		t.Fatalf("AWS was asked to terminate %v, want i-1", got)
	}
	if got := c.cloudNodes(); len(got) != 1 || got[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_DESTROYING || got[0].Detail != "no work for 30m" {
		t.Fatalf("cloud ls once idle: %+v", got)
	}
	aws.to("i-1", "terminated")
	c.clock.advance(time.Minute) // its worker's last heartbeat is stale
	c.heartbeat()
	c.tickCloud()
	all := c.cloudNodes("--all")
	if len(all) != 1 || all[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_DESTROYED {
		t.Fatalf("cloud ls --all once terminated: %+v", all)
	}
	// By the second, not the hour: some 31 minutes of $0.665 an hour.
	if cost := all[0].CostUsd; cost < 0.34 || cost > 0.37 {
		t.Fatalf("it cost $%.4f, want about $0.35", cost)
	}
}

// Whatever runs on it, a server is deleted at its --max-lifetime, which AWS
// nodes always have.
func TestAWSCloudNodeDeletedAtItsLifetimeWhileBusy(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)
	for _, bad := range []string{"0", "25h"} {
		if _, e := c.fails("cloud", "create", "--provider", "aws", "--region", "us-east-2", "--max-lifetime", bad); e == nil || e.Code != api.CodeInvalidArgs || !strings.Contains(e.Message, "has to have a limit, of at most 24h") {
			t.Fatalf("cloud create --max-lifetime %s = %+v, want INVALID_ARGS", bad, e)
		}
	}
	n := c.createAWS("--max-lifetime", "2h", "--idle-destroy-after", "0")
	beat := c.bringUp(aws, n)
	busy := &pb.NodeActivity{Commands: 1}
	for range 11 {
		c.clock.advance(10 * time.Minute)
		c.heartbeat()
		beat(busy)
		c.tickCloud()
	}
	if got := aws.terminated(); len(got) != 0 {
		t.Fatalf("deleted before its 2h: %v", got)
	}
	c.clock.advance(11 * time.Minute)
	c.heartbeat()
	beat(busy)
	c.tickCloud()
	if got := aws.terminated(); !slices.Equal(got, []string{"us-east-2/i-1"}) {
		t.Fatalf("past its 2h, busy: AWS was asked to terminate %v, want i-1", got)
	}
	if got := c.cloudNodes(); len(got) != 1 || got[0].Detail != "reached its --max-lifetime" {
		t.Fatalf("cloud ls past its lifetime: %+v", got)
	}
}

// No instance is left running and forgotten: not one whose order's answer
// was lost, nor one no cloud node owns in whichever region, nor one whose
// deletion AWS failed, nor one that never came up.
func TestAWSCloudServersNeverLeftRunning(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)

	// One answer lost: asked again with the same token, it is the same server.
	aws.set(func(f *fakeAWS) { f.lostAnswers = 1 })
	first := c.createAWS()
	if got := aws.alive(); !slices.Equal(got, []string{"i-1"}) || first.InstanceId != "i-1" {
		t.Fatalf("an order asked twice made %v, and the node has %s", got, first.InstanceId)
	}
	c.ok(nil, "cloud", "destroy", first.Hostname)
	aws.to("i-1", "terminated")
	c.tickCloud()

	// Every answer lost: found by its order, though its label changed since.
	aws.set(func(f *fakeAWS) { f.lostAnswers = 4 })
	if _, e := c.fails("cloud", "create", "--provider", "aws", "--region", "us-east-2"); e == nil || e.Code != api.CodeProviderFailed || !strings.HasPrefix(e.Message, "aws did not confirm the order: ") {
		t.Fatalf("cloud create whose answers are lost = %+v, want PROVIDER_FAILED", e)
	}
	aws.set(func(f *fakeAWS) { f.instances["i-2"].tags["Name"] = "renamed by a tag policy" })
	c.tickCloud()
	got := c.cloudNodes()
	if len(got) != 1 || got[0].InstanceId != "i-2" {
		t.Fatalf("cloud ls once the reconciler looked for its server: %+v", got)
	}

	// Strays go, in every region; another cluster's stay.
	far, near := aws.add("us-west-2", "hotbed aws-us-west-2-dead", "hotbed-"+c.id), aws.add("us-east-1", "", "hotbed-"+c.id)
	foreign := aws.add("us-east-2", "hotbed aws-us-east-2-0ther", "hotbed-othercluster")
	c.tickCloud()
	if got := aws.alive(); !slices.Equal(got, []string{"i-2", foreign}) {
		t.Fatalf("after a sweep %v run, want i-2 and %s, not %s or %s", got, foreign, far, near)
	}

	for _, args := range [][]string{{"rm-secret", "aws"}, {"set-secret", "aws", "--value", fakeAwsSecret}} {
		if _, e := c.fails(append([]string{"cloud"}, args...)...); e == nil || e.Code != api.CodeConflict {
			t.Fatalf("cloud %s with a node up = %+v, want CONFLICT", args[0], e)
		}
	}

	// It never comes up: failed after an hour, kept 30m for a look, deleted;
	// and AWS failing that is asked again.
	aws.to("i-2", "running")
	c.clock.advance(61 * time.Minute)
	c.heartbeat()
	c.tickCloud()
	if got := c.cloudNodes(); len(got) != 1 || got[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_FAILED {
		t.Fatalf("cloud ls an hour after its order: %+v", got)
	}
	aws.set(func(f *fakeAWS) { f.refuseTerminate = true })
	c.clock.advance(31 * time.Minute)
	c.heartbeat()
	if err := c.harness.DoJSON(t.Context(), c.doName, http.MethodPost, "/__test/tick-cloud", map[string]any{}, nil); err == nil {
		t.Fatal("a reconcile whose delete AWS failed reported no error")
	}
	aws.set(func(f *fakeAWS) { f.refuseTerminate = false })
	c.tickCloud()
	if got := aws.alive(); !slices.Equal(got, []string{foreign}) {
		t.Fatalf("%v still run, want only the other cluster's %s", got, foreign)
	}
	aws.to("i-2", "terminated")
	c.tickCloud()
	if got := c.cloudNodes(); len(got) != 0 {
		t.Fatalf("cloud ls once all are gone: %+v", got)
	}
	c.ok(nil, "cloud", "rm-secret", "aws")
}

// A lost order's server whose cluster tag is gone is in no sweep's list: it is
// found by its order before that is given up, and stays in cloud ls.
func TestAWSCloudLostOrderWithoutItsTag(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)
	aws.set(func(f *fakeAWS) { f.lostAnswers = 4 })
	if _, e := c.fails("cloud", "create", "--provider", "aws", "--region", "us-east-2"); e == nil || e.Code != api.CodeProviderFailed {
		t.Fatalf("cloud create whose answers are lost = %+v, want PROVIDER_FAILED", e)
	}
	aws.set(func(f *fakeAWS) { delete(f.instances["i-1"].tags, "hotbed") })
	c.tickCloud()
	if got := c.cloudNodes(); len(got) != 1 || got[0].InstanceId != "" {
		t.Fatalf("cloud ls while its order is looked for: %+v", got)
	}
	c.clock.advance(61 * time.Minute)
	c.heartbeat()
	c.tickCloud()
	if got := c.cloudNodes(); len(got) != 1 || got[0].InstanceId != "i-1" {
		t.Fatalf("cloud ls once its order is overdue: %+v", got)
	}
	c.ok(nil, "cloud", "destroy", c.cloudNodes()[0].Hostname)
	if got := aws.alive(); len(got) != 0 {
		t.Fatalf("%v still run", got)
	}
}

// EC2's lists run behind: a server just made and not listed is not given up,
// so it is still known when it is to be deleted.
func TestAWSCloudNodeNotYetListed(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)
	aws.set(func(f *fakeAWS) { f.unlisted = true })
	n := c.createAWS()
	c.tickCloud()
	if got := c.cloudNodes(); len(got) != 1 || got[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_CREATING {
		t.Fatalf("cloud ls while EC2 does not list its server: %+v", got)
	}
	c.ok(nil, "cloud", "destroy", n.Hostname)
	c.tickCloud()
	if got := c.cloudNodes(); len(got) != 1 || got[0].State != pb.CloudNodeState_CLOUD_NODE_STATE_DESTROYING {
		t.Fatalf("cloud ls once destroyed, unlisted: %+v", got)
	}
	if got := aws.alive(); len(got) != 0 {
		t.Fatalf("%v still run", got)
	}
}

// What AWS will not do is said before a node is made of it, and a refused
// order leaves none.
func TestAWSCloudRefusals(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)
	for _, x := range []struct {
		name, secret string
		code         api.Code
		message      string
	}{
		{"no lines", "AKIA/secret", api.CodeInvalidArgs, "the aws secret "},
		{"no secret key", "AWS_ACCESS_KEY_ID=" + fakeAwsKeyID, api.CodeInvalidArgs, "the aws secret sets no AWS_SECRET_ACCESS_KEY"},
		{"a wrong key", strings.Replace(fakeAwsSecret, fakeAwsKeyID, "AKIAOTHER", 1), api.CodeNotAuthorized, "aws "},
	} {
		if _, e := c.failsIn(x.secret, "cloud", "set-secret", "aws", "--file", "-"); e == nil || e.Code != x.code || !strings.HasPrefix(e.Message, x.message) {
			t.Errorf("set-secret aws with %s = %+v, want %s %q", x.name, e, x.code, x.message)
		}
	}
	aws.set(func(f *fakeAWS) { f.noOrders = true })
	if _, e := c.failsIn(fakeAwsSecret, "cloud", "set-secret", "aws", "--file", "-"); e == nil || e.Code != api.CodeNotAuthorized || !strings.Contains(e.Message, "RunInstances") {
		t.Errorf("set-secret aws with a key that may not order = %+v, want NOT_AUTHORIZED", e)
	}
	aws.set(func(f *fakeAWS) { f.noOrders = false })

	for _, x := range []struct {
		args    []string
		code    api.Code
		message string
	}{
		{[]string{"--provider", "gcp"}, api.CodeInvalidArgs, "no cloud provider is called gcp"},
		{[]string{"--provider", "aws", "--region", "us-east-1"}, api.CodeInvalidArgs, "r8id.2xlarge can't run a cloud node: the account has no default network there (aws ec2 create-default-vpc --region us-east-1)"},
		{[]string{"--provider", "aws", "--region", "us-east-2", "--plan", "r8id.metal-48xl"}, api.CodeInvalidArgs, "r8id.metal-48xl can't run a cloud node: it has 192 vCPUs, and the account may run 64 there"},
		{[]string{"--provider", "aws", "--region", "eu-west-1"}, api.CodeProviderFailed, "aws has no r8id.2xlarge in stock in eu-west-1"},
		{nil, api.CodeNotInitialized, "cloud nodes need the secret vultr"},
	} {
		if _, e := c.fails(append([]string{"cloud", "create"}, x.args...)...); e == nil || e.Code != x.code || e.Message != x.message {
			t.Errorf("cloud create %v = %+v, want %s %q", x.args, e, x.code, x.message)
		}
	}
	if got := c.cloudNodes("--all"); len(got) != 0 {
		t.Fatalf("refused creates left nodes: %+v", got)
	}

	// Refused as it is ordered: no node is left, nor looked for.
	aws.set(func(f *fakeAWS) { f.noCapacity = true })
	if _, e := c.fails("cloud", "create", "--provider", "aws", "--region", "us-east-2"); e == nil || e.Code != api.CodeProviderFailed || !strings.Contains(e.Message, "InsufficientInstanceCapacity") {
		t.Fatalf("cloud create with no capacity = %+v, want PROVIDER_FAILED", e)
	}
	if got := c.cloudNodes(); len(got) != 0 {
		t.Fatalf("a refused order left %+v", got)
	}
}

// A metal server is one plan of five, and asks for no nested virtualization:
// it has the real thing.
func TestAWSCloudMetal(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)
	aws.set(func(f *fakeAWS) { f.noNetwork = nil })
	var n pb.CloudNode
	c.ok(&n, "cloud", "create", "--provider", "aws", "--region", "us-east-1", "--plan", "r8id.metal-48xl")
	if n.Region != "us-east-1" || n.HourlyUsd != 15.96672 || n.DeleteAt == nil {
		t.Fatalf("cloud create of a metal server made %+v", &n)
	}
	if aws.lastOrder().Has("CpuOptions.NestedVirtualization") {
		t.Fatal("a metal server's order asks for nested virtualization, which EC2 refuses")
	}
	c.ok(nil, "cloud", "destroy", n.Hostname)
	if got := aws.alive(); len(got) != 0 {
		t.Fatalf("%v still run", got)
	}
}

// The access key's policy, which scripts/setup-aws-cloud.sh writes, allows
// just the types and regions the controller uses, and is short enough to be
// a user's inline policy.
func TestAWSCloudPolicyMatchesTheController(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("../../cf-controller/src/cloud/aws.ts")
	if err != nil {
		t.Fatal(err)
	}
	quoted := func(from, to string) []string {
		_, rest, ok := strings.Cut(string(src), from)
		block, _, ok2 := strings.Cut(rest, to)
		if !ok || !ok2 {
			t.Fatalf("aws.ts has no %q", from)
		}
		var names []string
		for _, m := range regexp.MustCompile(`(?m)^\s*"([^"]+)"[,:]`).FindAllStringSubmatch(block, -1) {
			names = append(names, m[1])
		}
		return names
	}
	out, err := exec.Command("bash", "../../scripts/setup-aws-cloud.sh", "--print-policy", "123456789012", strings.Repeat("c", 32)).Output()
	if err != nil {
		t.Fatalf("setup-aws-cloud.sh --print-policy: %v", err)
	}
	if n := len(strings.TrimSpace(string(out))); n > 2048 {
		t.Errorf("the policy has %d characters; IAM takes 2048", n)
	}
	var policy struct {
		Statement []struct {
			Effect    string
			Condition map[string]map[string]any
		}
	}
	if err := json.Unmarshal(out, &policy); err != nil {
		t.Fatal(err)
	}
	named := func(op, key string) (names []string) {
		for _, s := range policy.Statement {
			list, _ := s.Condition[op][key].([]any)
			for _, x := range list {
				names = append(names, x.(string))
			}
		}
		return names
	}
	if got, want := named("StringEquals", "ec2:InstanceType"), quoted("export const AWS_PLANS = [", "]"); len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("the policy allows the types %v, and the controller orders %v", got, want)
	}
	if got, want := named("StringNotEquals", "aws:RequestedRegion"), quoted("export const AWS_REGIONS: Record<string, string> = {", "}"); len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("the policy keeps the key to %v, and the controller uses %v", got, want)
	}
}

// One region that can't be asked holds up no other's deletions, nor the
// deadline of a node of its own.
func TestAWSCloudDeletesWhileARegionIsDown(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)
	n := c.createAWS("--max-lifetime", "1h")
	stray := aws.add("us-west-2", "", "hotbed-"+c.id)
	aws.set(func(f *fakeAWS) { f.down = map[string]bool{"us-east-2": true} })
	c.clock.advance(61 * time.Minute)
	c.heartbeat()
	if err := c.harness.DoJSON(t.Context(), c.doName, http.MethodPost, "/__test/tick-cloud", map[string]any{}, nil); err == nil {
		t.Fatal("a reconcile that could not ask a region reported no error")
	}
	if got := aws.alive(); len(got) != 0 {
		t.Fatalf("%v still run, want neither the overdue %s nor the stray %s", got, n.InstanceId, stray)
	}
}

// The key does not change under an order: one replaced or removed while an
// order is made ready stops the order, and one being checked is not kept if a
// node was ordered meanwhile.
func TestAWSCloudKeyDoesNotChangeUnderAnOrder(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)

	// Removed while create asks what is offered.
	var removed bool
	aws.set(func(f *fakeAWS) {
		f.onPrices = func() {
			c.ok(nil, "cloud", "rm-secret", "aws")
			removed = true
		}
	})
	if _, e := c.fails("cloud", "create", "--provider", "aws", "--region", "us-east-2"); e == nil || e.Code != api.CodeConflict || !removed {
		t.Fatalf("cloud create whose key is removed meanwhile (%t) = %+v, want CONFLICT", removed, e)
	}
	if got := aws.alive(); len(got) != 0 {
		t.Fatalf("%v run with no key to end them", got)
	}
	c.okIn(fakeAwsSecret, nil, "cloud", "set-secret", "aws", "--file", "-")

	// Ordered while set-secret checks a new key.
	aws.set(func(f *fakeAWS) { f.onPrices = func() { c.createAWS() } })
	if _, e := c.failsIn(strings.Replace(fakeAwsSecret, "aws-test-key", "another-key", 1), "cloud", "set-secret", "aws", "--file", "-"); e == nil || e.Code != api.CodeConflict {
		t.Fatalf("set-secret aws with a node ordered meanwhile = %+v, want CONFLICT", e)
	}
	if got := aws.alive(); len(got) != 1 {
		t.Fatalf("%v run, want the one ordered", got)
	}
}

// A server joins only under its node's name, which its config is kept by and
// runs name it by: not under the one EC2 gave it.
func TestAWSCloudNodeJoinsUnderItsOwnName(t *testing.T) {
	t.Parallel()
	c, aws := newAWSCluster(t)
	n := c.createAWS()
	token := bootScriptValue(t, aws.bootScript(), "TOKEN")
	joiner, _, err := api.Controller(strings.TrimPrefix(c.ctrlSrv.URL, "http://"), http.DefaultClient, api.AuthInterceptor(token, "wcloudnode1", "ip-172-31-1-2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := joiner.Join(t.Context(), &pb.JoinRequest{}); err == nil || api.FromConnect(err).Code != api.CodeInvalidArgs || !strings.Contains(err.Error(), n.Hostname+"'s server joins as ip-172-31-1-2") {
		t.Fatalf("a join under EC2's name = %v, want INVALID_ARGS", err)
	}
	c.bringUp(aws, n)
}

// A provider that can't be asked hides no other's plans, and is named.
func TestCloudOffersWithoutOneProvider(t *testing.T) {
	t.Parallel()
	c, _ := newCloudCluster(t)
	c.setCloudSecrets()
	aws := newFakeAWS(t)
	if err := c.harness.DoJSON(t.Context(), c.doName, http.MethodPost, "/__test/config", map[string]any{"awsApiBase": aws.srv.URL}, nil); err != nil {
		t.Fatal(err)
	}
	c.okIn(fakeAwsSecret, nil, "cloud", "set-secret", "aws", "--file", "-")
	var offers pb.ListCloudOffersResponse
	c.ok(&offers, "cloud", "offers")
	if len(offers.Unavailable) != 0 || offers.DefaultRegions["vultr"] != "ewr" || offers.DefaultRegions["aws"] != "us-east-2" || len(offers.Offers) != 5 {
		t.Fatalf("cloud offers of both providers: %+v", &offers)
	}

	// Vultr is reached through a worker, and none is online.
	c.nodes[0].halt()
	c.clock.advance(api.OnlineWindow + time.Second)
	c.ok(&offers, "cloud", "offers")
	if len(offers.Unavailable) != 1 || offers.Unavailable[0].Provider != "vultr" || !strings.HasPrefix(offers.Unavailable[0].Error, "no worker is online") ||
		len(offers.DefaultRegions) != 1 || offers.DefaultRegions["aws"] != "us-east-2" || len(offers.Offers) != 3 {
		t.Fatalf("cloud offers with Vultr out of reach: %+v", &offers)
	}
	code, out, stderr := c.hotbed("cloud", "offers")
	if code != 0 || !strings.Contains(out, "r8id.2xlarge") || !strings.Contains(out, "\nvultr could not be asked: no worker is online to reach Vultr through") {
		t.Fatalf("cloud offers with Vultr out of reach: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
	// Asked for by name, it is an error.
	if _, e := c.fails("cloud", "offers", "--provider", "vultr"); e == nil || e.Code != api.CodeProviderFailed {
		t.Fatalf("cloud offers --provider vultr = %+v, want PROVIDER_FAILED", e)
	}
}
