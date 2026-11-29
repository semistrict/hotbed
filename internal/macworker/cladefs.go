package macworker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/diskhold"
	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
	"github.com/semistrict/hotbed/internal/statedir"
)

// The cladefs daemon machined embeds keeps its cells in the bucket every
// node's do, under the master key every node's daemon has: the cluster's
// cladefs secrets, which the controller gives a joined worker
// (GetCladefsSecrets), as it gives a cloud node's first boot. Its cells are
// then other nodes' to fork, and the controller's collector sweeps the ones
// it deletes. hotbed's daemon writes the daemon's configuration, cladefsd's
// TOML, which machined reads (--cladefs-config), each time it starts
// machined, from the secrets the controller gives then.

// cladefsDaemon is how machined's cladefs daemon is configured: what
// startMachined runs it with.
type cladefsDaemon struct {
	// config is its TOML, machined's --cladefs-config.
	config string
	// env is the secrets' environment file's variables (the bucket's
	// credentials), machined's environment beside the daemon's own.
	env []string
	// bucket is the bucket its cells are in (CLADEFSD_BUCKET).
	bucket string
}

// cladefsSecretsTimeout bounds asking the controller for the secrets.
const cladefsSecretsTimeout = 30 * time.Second

// prepareCladefs writes machined's cladefs daemon's configuration, from the
// cladefs secrets the controller gives now, or, if it cannot be asked, the
// ones it gave last: the bucket they name is the same one.
func (s *Supervisor) prepareCladefs(ctx context.Context) (cladefsDaemon, error) {
	p := s.Paths
	for _, d := range []string{p.cladefsSecrets(), p.cladefsDisk(), p.cladefsEphemeral(), p.cladefsTenants()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return cladefsDaemon{}, err
		}
	}
	secrets, err := s.fetchCladefsSecrets(ctx)
	switch {
	case err == nil:
		if err := writeSecret(p.cladefsEnv(), secrets.GetCladefsdEnv()); err != nil {
			return cladefsDaemon{}, err
		}
		if err := writeSecret(p.cladefsMasterKey(), secrets.GetMasterKey()); err != nil {
			return cladefsDaemon{}, err
		}
	case unanswered(err) && fileExists(p.cladefsMasterKey()) && fileExists(p.cladefsEnv()):
		s.Log.Warn("macworker: ask the controller for the cladefs secrets; starting machined with the ones it gave last", "err", err)
	default:
		// The controller has none, or none for this worker, or never gave
		// them: machined has no bucket to keep its cells in.
		return cladefsDaemon{}, fmt.Errorf("the cladefs secrets machined runs with: %w", api.FromConnect(err))
	}
	raw, err := os.ReadFile(p.cladefsEnv())
	if err != nil {
		return cladefsDaemon{}, err
	}
	env, err := parseEnvFile(string(raw))
	if err != nil {
		return cladefsDaemon{}, fmt.Errorf("the cladefs secrets' environment file (cladefsd-env): %w", err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(p.cladefsDisk(), &st); err != nil {
		return cladefsDaemon{}, fmt.Errorf("statfs %s: %w", p.cladefsDisk(), err)
	}
	toml, err := cladefsTOML(p, env, uint64(st.Blocks)*uint64(st.Bsize))
	if err != nil {
		return cladefsDaemon{}, err
	}
	if err := writeFileAtomic(p.cladefsConfig(), []byte(toml), 0o600); err != nil {
		return cladefsDaemon{}, err
	}
	d := cladefsDaemon{config: p.cladefsConfig(), bucket: env.get("CLADEFSD_BUCKET")}
	for _, kv := range env {
		d.env = append(d.env, kv.key+"="+kv.value)
	}
	return d, nil
}

// removeOwnBucket removes the bucket of its own, and its disk, a machined an
// older daemon started kept its cells in (Paths.ownBucket), once machined
// serves on the cluster's: nothing reads it then. The worker forgot every
// cell in it as its daemon left it (internal/worker/cladefs_store.go), and
// none of them is in the cluster's bucket to collect. It is a Mac's
// hundreds of GiB, removed once; one that fails is tried again as machined
// next starts.
func (s *Supervisor) removeOwnBucket() {
	dir := s.Paths.ownBucket()
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return
	}
	start := time.Now()
	if err := os.RemoveAll(dir); err != nil {
		s.Log.Warn("macworker: remove the cladefs bucket of its own an older daemon's machined kept its cells in", "dir", dir, "err", err)
		return
	}
	s.Log.Info("macworker: removed the cladefs bucket of its own an older daemon's machined kept its cells in", "dir", dir, "took", time.Since(start))
}

// unanswered reports whether err says the controller could not be asked, or
// failed answering, rather than what it answered.
func unanswered(err error) bool {
	c := api.CodeOf(err)
	return c == api.CodeControllerUnreachable || c == api.CodeInternal
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// fetchCladefsSecrets asks the controller the worker joined for the cladefs
// secrets, as the worker.
func (s *Supervisor) fetchCladefsSecrets(ctx context.Context) (*pb.CladefsSecrets, error) {
	cfg, err := statedir.Load(s.Paths.Worker)
	if err != nil {
		return nil, err
	}
	w := cfg.Worker
	if w == nil {
		return nil, fmt.Errorf("%s holds no worker", s.Paths.Worker)
	}
	hc := s.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	cluster, _, err := api.Controller(w.Controller, hc, api.AuthInterceptor(w.Token, w.NodeID, w.Host))
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, cladefsSecretsTimeout)
	defer cancel()
	return cluster.GetCladefsSecrets(cctx, &pb.GetCladefsSecretsRequest{ClusterId: w.ClusterID})
}

// cladefsTOML is the daemon's configuration for a disk of size bytes: the
// bucket and placement token env names, the master key, one disk of hotbed's
// under p.Cladefs keeping diskhold's share of the disk free, its part cache
// capped at diskhold's, and an ephemeral cells' journal, for the workspaces'
// cells, which never upload.
func cladefsTOML(p Paths, env envVars, size uint64) (string, error) {
	bucket := env.get("CLADEFSD_BUCKET")
	if bucket == "" {
		return "", errors.New("the cladefs secrets' environment file (cladefsd-env) names no bucket (CLADEFSD_BUCKET)")
	}
	token, err := strconv.ParseUint(env.get("CLADEFSD_TOKEN"), 10, 64)
	if err != nil || token == 0 {
		return "", fmt.Errorf("the cladefs secrets' environment file (cladefsd-env) names no placement token (CLADEFSD_TOKEN %q)", env.get("CLADEFSD_TOKEN"))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# hotbed's daemon writes this as it starts machined (internal/macworker/cladefs.go).\n\n")
	fmt.Fprintf(&b, "[daemon]\ntoken = %d\ntenants_dir = %s\n\n", token, tomlString(p.cladefsTenants()))
	fmt.Fprintf(&b, "[bucket]\nurl = %s\n\n", tomlString(bucket))
	fmt.Fprintf(&b, "[kms]\nmaster_key_file = %s\n\n", tomlString(p.cladefsMasterKey()))
	fmt.Fprintf(&b, "[disk]\nheadroom = \"%d%%\"\ncache_cap = %d\nephemeral_journal = %s\n\n",
		diskhold.Percent, size/100*diskhold.CachePercent, tomlString(p.cladefsEphemeral()))
	fmt.Fprintf(&b, "[[disks]]\npath = %s\n", tomlString(p.cladefsDisk()))
	return b.String(), nil
}

// tomlString is s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

type envVar struct{ key, value string }

// envVars are an environment file's variables, in order.
type envVars []envVar

func (e envVars) get(key string) string {
	for _, kv := range e {
		if kv.key == key {
			return kv.value
		}
	}
	return ""
}

// parseEnvFile reads a systemd environment file, as cladefsd's is
// (EnvironmentFile=): KEY=VALUE lines, a value in quotes or not, and
// comments.
func parseEnvFile(text string) (envVars, error) {
	var out envVars
	sc := bufio.NewScanner(strings.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" || strings.ContainsAny(key, " \t") {
			return nil, fmt.Errorf("line %d is no KEY=VALUE", n)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		out = append(out, envVar{key, value})
	}
	return out, sc.Err()
}

// writeSecret writes a secret to path, readable by its owner alone.
func writeSecret(path, value string) error {
	if value == "" {
		return fmt.Errorf("the controller gave an empty %s", filepath.Base(path))
	}
	return writeFileAtomic(path, []byte(value), 0o600)
}

// writeFileAtomic replaces path with data, of mode: a reader sees the old
// file or the new one.
func writeFileAtomic(path string, data []byte, mode fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
