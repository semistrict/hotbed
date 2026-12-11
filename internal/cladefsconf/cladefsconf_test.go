package cladefsconf

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// digestVector is the digest of vectorEnv and vectorKey, which the
// controller's test (cf-controller/test/cladefs-secrets.test.ts) computes
// too: a node and the controller must agree on it, or every node is refused.
const (
	vectorEnv    = "# the bucket\nCLADEFSD_BUCKET=s3://old\nCLADEFSD_TOKEN=7\nAWS_ENDPOINT=\"https://acct.r2.example\"\nAWS_SECRET_ACCESS_KEY=s3cr=t\nCLADEFSD_BUCKET=s3://cells\n"
	vectorKey    = "master-key-bytes\n"
	digestVector = "819dc4eb20af9401e7aea63d472a4fbfee4223ea595a5f11f04687558a414025"
)

func TestStoreDigestsWhatTheSecretsSay(t *testing.T) {
	got, err := Secrets{Env: vectorEnv, MasterKey: []byte(vectorKey)}.Store()
	if err != nil {
		t.Fatal(err)
	}
	want := &pb.CladefsStore{Bucket: "s3://cells", Endpoint: "https://acct.r2.example", SecretsDigest: digestVector}
	if !proto.Equal(got, want) {
		t.Fatalf("Store = %v, want %v", got, want)
	}
	// The same variables, reordered, unquoted, without comments: the same.
	same := "AWS_SECRET_ACCESS_KEY=s3cr=t\nAWS_ENDPOINT=https://acct.r2.example\nCLADEFSD_TOKEN=7\nCLADEFSD_BUCKET=s3://cells"
	if s, _ := (Secrets{Env: same, MasterKey: []byte(vectorKey)}).Store(); s.GetSecretsDigest() != digestVector {
		t.Fatalf("the same variables digest %s, want %s", s.GetSecretsDigest(), digestVector)
	}
	// A host's own variables are no secrets.
	if s, _ := (Secrets{Env: same + "\nCLADEFSD_PEER_ADDRESS=10.0.0.1:9185\n", MasterKey: []byte(vectorKey)}).Store(); s.GetSecretsDigest() != digestVector {
		t.Fatalf("a host's own variable changed the digest to %s", s.GetSecretsDigest())
	}
	// Another credential, or master key: another digest.
	for name, s := range map[string]Secrets{
		"secret key": {Env: same + "\nAWS_SECRET_ACCESS_KEY=other", MasterKey: []byte(vectorKey)},
		"master key": {Env: same, MasterKey: []byte("master-key-bytes")},
	} {
		if st, _ := s.Store(); st.GetSecretsDigest() == digestVector {
			t.Errorf("another %s digests alike", name)
		}
	}
}

func TestStoreRefusesSecretsNamingNoBucket(t *testing.T) {
	for env, want := range map[string]string{
		"CLADEFSD_TOKEN=7\n": "the cladefs secrets' environment file (cladefsd-env) names no bucket (CLADEFSD_BUCKET)",
		"not a variable\n":   "the cladefs secrets' environment file (cladefsd-env): line 1 is no KEY=VALUE",
	} {
		if _, err := (Secrets{Env: env, MasterKey: []byte("k")}).Store(); err == nil || err.Error() != want {
			t.Errorf("Store(%q) = %v, want %q", env, err, want)
		}
	}
	if _, err := (Secrets{Env: "CLADEFSD_BUCKET=s3://c\n"}).Store(); err == nil || err.Error() != "the cladefs master key file is empty" {
		t.Errorf("Store without a master key = %v", err)
	}
}

func TestWriteKeepsModeAndEndsEnvInNewline(t *testing.T) {
	dir := t.TempDir()
	f := Files{Env: filepath.Join(dir, "cladefsd.env"), MasterKey: filepath.Join(dir, "master-key")}
	if err := os.WriteFile(f.Env, []byte("CLADEFSD_BUCKET=s3://old\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := f.Write(Secrets{Env: "CLADEFSD_BUCKET=s3://cells", MasterKey: []byte(vectorKey)}); err != nil {
		t.Fatal(err)
	}
	got, err := f.Read()
	if err != nil {
		t.Fatal(err)
	}
	if got.Env != "CLADEFSD_BUCKET=s3://cells\n" || string(got.MasterKey) != vectorKey {
		t.Fatalf("Read = %q, %q", got.Env, got.MasterKey)
	}
	for path, want := range map[string]os.FileMode{f.Env: 0o640, f.MasterKey: 0o600} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != want {
			t.Errorf("%s mode %v, want %v", filepath.Base(path), st.Mode().Perm(), want)
		}
	}
	if err := f.Write(Secrets{Env: " \n", MasterKey: []byte("k")}); err == nil {
		t.Fatal("Write of an empty environment file succeeded")
	}
}

// An environment file is systemd's: comments, blank lines, values quoted or
// not; the last of a key's values is its value.
func TestParseEnv(t *testing.T) {
	got, err := ParseEnv("# c\n\nA=1\n B = 'two words' \n;x\nC=\"q\"\nD=\nA=2\n")
	if err != nil {
		t.Fatal(err)
	}
	want := Env{{"A", "1"}, {"B", "two words"}, {"C", "q"}, {"D", ""}, {"A", "2"}}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseEnv = %q, want %q", got, want)
	}
	if got.Get("A") != "2" {
		t.Fatalf("Get(A) = %q, want the last value, 2", got.Get("A"))
	}
	if _, err := ParseEnv("A=1\nnot a variable\n"); err == nil || err.Error() != "line 2 is no KEY=VALUE" {
		t.Fatalf("ParseEnv of a bad line: error = %v, want line 2 is no KEY=VALUE", err)
	}
}

// The file a host's daemon moves onto the cluster's secrets by is the
// cluster's, and the host's own variables that are no secret: its old
// secrets go, its own settings stay.
func TestMergeKeepsTheHostsOwnVariables(t *testing.T) {
	local := "# by hand\nCLADEFSD_BUCKET=s3://old\nAWS_SECRET_ACCESS_KEY=old\nCLADEFSD_PEER_ADDRESS=10.0.0.1:9185\nCLADEFSD_DRAIN=60\n"
	cluster := "CLADEFSD_BUCKET=s3://cells\nCLADEFSD_TOKEN=7\nCLADEFSD_DRAIN=30"
	want := "CLADEFSD_BUCKET=s3://cells\nCLADEFSD_TOKEN=7\nCLADEFSD_DRAIN=30\n# this host's own, kept by its hotbed worker\nCLADEFSD_PEER_ADDRESS=10.0.0.1:9185\n"
	if got := Merge(local, cluster); got != want {
		t.Fatalf("Merge =\n%s\nwant\n%s", got, want)
	}
	if got := Merge("CLADEFSD_BUCKET=s3://old\n", cluster); got != cluster+"\n" {
		t.Fatalf("Merge of a file of secrets alone = %q, want the cluster's", got)
	}
}

func TestWriteUpdatesSiblingTOMLBucketURL(t *testing.T) {
	dir := t.TempDir()
	f := Files{Env: filepath.Join(dir, "cladefsd.env"), MasterKey: filepath.Join(dir, "master-key")}
	tomlPath := filepath.Join(dir, "cladefs.toml")
	initial := "[daemon]\nvm_socket = \"/run/cladefsd/vm.sock\"\n\n[bucket]\nurl = \"s3://old\"\n\n[[disks]]\npath = \"/mnt/nvme0\"\n"
	if err := os.WriteFile(tomlPath, []byte(initial), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := f.Write(Secrets{Env: "CLADEFSD_BUCKET=s3://new-bucket/prod\nCLADEFSD_TOKEN=7\n", MasterKey: []byte(vectorKey)}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "[daemon]\nvm_socket = \"/run/cladefsd/vm.sock\"\n\n[bucket]\nurl = \"s3://new-bucket/prod\"\n\n[[disks]]\npath = \"/mnt/nvme0\"\n"
	if string(got) != want {
		t.Fatalf("cladefs.toml =\n%s\nwant\n%s", string(got), want)
	}
	st, err := os.Stat(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o640 {
		t.Errorf("cladefs.toml mode %v, want 0640", st.Mode().Perm())
	}
}

func TestReadSupplementsEnvFromTOML(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "master-key")
	envPath := filepath.Join(dir, "cladefsd.env")
	tomlPath := filepath.Join(dir, "cladefsd.toml")
	if err := os.WriteFile(keyPath, []byte(vectorKey), 0o600); err != nil {
		t.Fatal(err)
	}
	// CladeFS.app strips CLADEFSD_TOKEN from secrets/cladefsd.env and keeps
	// [daemon].token and [bucket].url in cladefsd.toml.
	envWithoutToken := "AWS_ENDPOINT=\"https://acct.r2.example\"\nAWS_SECRET_ACCESS_KEY=s3cr=t\n"
	if err := os.WriteFile(envPath, []byte(envWithoutToken), 0o600); err != nil {
		t.Fatal(err)
	}
	tomlText := "[daemon]\ntoken = 7 # monotonic\n\n[bucket]\nurl = \"s3://cells\"\n\n[kms]\nmaster_key_file = \"" + keyPath + "\"\n\n[[disks]]\npath = \"/tmp/disk\"\n"
	if err := os.WriteFile(tomlPath, []byte(tomlText), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := (Files{Env: envPath, Config: tomlPath}).Read()
	if err != nil {
		t.Fatalf("Read with Config: %v", err)
	}
	st, err := got.Store()
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	if st.GetBucket() != "s3://cells" || st.GetSecretsDigest() != digestVector {
		t.Fatalf("Store = %+v, want bucket s3://cells and digest %s", st, digestVector)
	}

	// Missing cladefsd.env is allowed when Config provides [bucket].url and [daemon].token.
	if err := os.Remove(envPath); err != nil {
		t.Fatal(err)
	}
	gotNoEnv, err := (Files{Env: envPath, Config: tomlPath}).Read()
	if err != nil {
		t.Fatalf("Read without env file: %v", err)
	}
	stNoEnv, err := gotNoEnv.Store()
	if err != nil {
		t.Fatalf("Store without env file: %v", err)
	}
	if stNoEnv.GetBucket() != "s3://cells" {
		t.Fatalf("Store without env file bucket = %q, want s3://cells", stNoEnv.GetBucket())
	}
}

func TestParseTOML(t *testing.T) {
	text := `
# comment
[daemon] # header comment
token = 1_000 # inline comment

[buckets.other]
url = "s3://wrong"

[bucket]
url = "s3://right/path"

[kms]
master_key_file = '/Users/u/.cladefs/secrets/master-key'

[[disks]]
url = "s3://ignored"
`
	got := ParseTOML(text)
	if got.Token != "1000" || got.BucketURL != "s3://right/path" || got.MasterKeyFile != "/Users/u/.cladefs/secrets/master-key" {
		t.Fatalf("ParseTOML = %+v", got)
	}
}
