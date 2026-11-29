package macworker

import (
	"testing"

	"golang.org/x/sys/unix"
)

// The daemon's configuration names the bucket and token of the secrets, the
// master key, hotbed's disk keeping diskhold's share free, the part cache
// capped at diskhold's, and the ephemeral journal.
func TestCladefsTOML(t *testing.T) {
	p := NewPaths("/Users/u/.hotbed")
	env, err := parseEnvFile(testCladefsEnv)
	if err != nil {
		t.Fatal(err)
	}
	got, err := cladefsTOML(p, env, 2_000_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	const want = `# hotbed's daemon writes this as it starts machined (internal/macworker/cladefs.go).

[daemon]
token = 7
tenants_dir = "/Users/u/.hotbed/machined/cladefs/tenants"

[bucket]
url = "s3://cells/v1"

[kms]
master_key_file = "/Users/u/.hotbed/machined/cladefs/secrets/master-key"

[disk]
headroom = "5%"
cache_cap = 200000000000
ephemeral_journal = "/Users/u/.hotbed/machined/cladefs/ephemeral"

[[disks]]
path = "/Users/u/.hotbed/machined/cladefs/disk"
`
	if got != want {
		t.Fatalf("cladefsTOML =\n%s\nwant\n%s", got, want)
	}
}

// Secrets without a bucket or a placement token make no configuration.
func TestCladefsTOMLNeedsTheBucketAndToken(t *testing.T) {
	p := NewPaths("/Users/u/.hotbed")
	for env, want := range map[string]string{
		"CLADEFSD_TOKEN=7\n":                       "the cladefs secrets' environment file (cladefsd-env) names no bucket (CLADEFSD_BUCKET)",
		"CLADEFSD_BUCKET=s3://cells\n":             `the cladefs secrets' environment file (cladefsd-env) names no placement token (CLADEFSD_TOKEN "")`,
		"CLADEFSD_BUCKET=s3://c\nCLADEFSD_TOKEN=0": `the cladefs secrets' environment file (cladefsd-env) names no placement token (CLADEFSD_TOKEN "0")`,
	} {
		vars, err := parseEnvFile(env)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cladefsTOML(p, vars, 1<<40); err == nil || err.Error() != want {
			t.Errorf("cladefsTOML(%q) error = %v, want %q", env, err, want)
		}
	}
}

// An environment file is systemd's: comments, blank lines, values quoted or
// not.
func TestParseEnvFile(t *testing.T) {
	got, err := parseEnvFile("# c\n\nA=1\n B = 'two words' \n;x\nC=\"q\"\nD=\n")
	if err != nil {
		t.Fatal(err)
	}
	want := envVars{{"A", "1"}, {"B", "two words"}, {"C", "q"}, {"D", ""}}
	if len(got) != len(want) {
		t.Fatalf("parseEnvFile = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parseEnvFile = %q, want %q", got, want)
		}
	}
	if _, err := parseEnvFile("A=1\nnot a variable\n"); err == nil || err.Error() != "line 2 is no KEY=VALUE" {
		t.Fatalf("parseEnvFile of a bad line: error = %v, want line 2 is no KEY=VALUE", err)
	}
}

// A TOML string escapes quotes, backslashes and control characters.
func TestTOMLString(t *testing.T) {
	if got, want := tomlString("a\"b\\c\nd"), `"a\"b\\c\u000ad"`; got != want {
		t.Fatalf("tomlString = %s, want %s", got, want)
	}
}

func diskSize(t *testing.T, dir string) uint64 {
	t.Helper()
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	return uint64(st.Blocks) * uint64(st.Bsize)
}
