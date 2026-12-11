// Package cladefsconf is what a node's cladefs daemon runs with: the
// cluster's cladefs secrets (the cloud secrets cladefsd-env and
// cladefs-master-key, which the controller gives a joined worker), the
// files they are kept in, and the bucket they name. Every node's daemon
// runs with the cluster's, so every node's cells are in one bucket.
//
// Digest is computed alike by the controller
// (cf-controller/src/cladefs-secrets.ts): a node whose digest is not the
// cluster's gets no work until it runs with the cluster's secrets.
package cladefsconf

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	pb "github.com/semistrict/hotbed/internal/gen/hotbed/v1"
)

// Var is one of an environment file's variables.
type Var struct{ Key, Value string }

// Env is an environment file's variables, in order.
type Env []Var

// Get is key's value, the last one an environment file sets as systemd
// reads it; "" if it sets none.
func (e Env) Get(key string) string {
	for i := len(e) - 1; i >= 0; i-- {
		if e[i].Key == key {
			return e[i].Value
		}
	}
	return ""
}

// ParseEnv reads a systemd environment file, as cladefsd's is
// (EnvironmentFile=): KEY=VALUE lines, a value in quotes or not, and
// comments.
func ParseEnv(text string) (Env, error) {
	var out Env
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
		out = append(out, Var{key, value})
	}
	return out, sc.Err()
}

// Secrets are the cladefs secrets a daemon runs with: its environment file
// (the bucket, CLADEFSD_BUCKET; the placement token, CLADEFSD_TOKEN; and the
// bucket's credentials, AWS_*) and its master key file.
type Secrets struct {
	Env       string
	MasterKey []byte
}

// Store describes the bucket s names and digests s: what a worker reports
// of its daemon (HeartbeatRequest.cladefs_store).
func (s Secrets) Store() (*pb.CladefsStore, error) {
	env, err := ParseEnv(s.Env)
	if err != nil {
		return nil, fmt.Errorf("the cladefs secrets' environment file (cladefsd-env): %w", err)
	}
	bucket := env.Get("CLADEFSD_BUCKET")
	if bucket == "" {
		return nil, errors.New("the cladefs secrets' environment file (cladefsd-env) names no bucket (CLADEFSD_BUCKET)")
	}
	if len(s.MasterKey) == 0 {
		return nil, errors.New("the cladefs master key file is empty")
	}
	return &pb.CladefsStore{Bucket: bucket, Endpoint: env.Get("AWS_ENDPOINT"), SecretsDigest: Digest(env, s.MasterKey)}, nil
}

// SecretKey reports whether an environment file's variable key is one of
// the cluster's secrets: the bucket (CLADEFSD_BUCKET), the placement token
// (CLADEFSD_TOKEN), and the bucket's endpoint and credentials (AWS_*). A
// host's file may set others of its own (its disks, its peer address),
// which are not the cluster's to say.
func SecretKey(key string) bool {
	return key == "CLADEFSD_BUCKET" || key == "CLADEFSD_TOKEN" || strings.HasPrefix(key, "AWS_")
}

// Digest is the hex SHA-256 of what env's secrets (SecretKey) and masterKey
// say: each secret's last value, KEY=VALUE\n in key order, a NUL, and the
// master key's bytes. Two files that set the same secrets, whatever their
// order, quoting, comments or other variables, digest alike.
func Digest(env Env, masterKey []byte) string {
	last := map[string]string{}
	for _, v := range env {
		if SecretKey(v.Key) {
			last[v.Key] = v.Value
		}
	}
	keys := make([]string, 0, len(last))
	for k := range last {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\n", k, last[k])
	}
	h.Write([]byte{0})
	h.Write(masterKey)
	return hex.EncodeToString(h.Sum(nil))
}

// Merge is the environment file a host's daemon runs with the cluster's
// secrets (cluster, the cloud secret cladefsd-env) by: the cluster's file,
// then the lines of the host's own file (local) setting a variable that is
// no secret and that the cluster's does not set, which stay the host's.
func Merge(local, cluster string) string {
	var b strings.Builder
	b.WriteString(strings.TrimRight(cluster, "\n"))
	b.WriteByte('\n')
	set := map[string]bool{}
	if env, err := ParseEnv(cluster); err == nil {
		for _, v := range env {
			set[v.Key] = true
		}
	}
	kept := false
	for _, line := range strings.Split(local, "\n") {
		env, err := ParseEnv(line)
		if err != nil || len(env) != 1 || SecretKey(env[0].Key) || set[env[0].Key] {
			continue
		}
		if !kept {
			b.WriteString("# this host's own, kept by its hotbed worker\n")
			kept = true
		}
		b.WriteString(strings.TrimSpace(line))
		b.WriteByte('\n')
	}
	return b.String()
}

// Files are where a daemon's secrets are kept: a Linux host's cladefsd.service
// reads /etc/cladefs (DefaultFiles); on macOS, CladeFS.app keeps them under
// ~/.cladefs/ (cladefsd.toml + secrets/{cladefsd.env,master-key}).
type Files struct {
	Env       string `json:"env"`
	MasterKey string `json:"masterKey"`
	// Config is an optional cladefsd.toml whose [bucket].url, [daemon].token,
	// and [kms].master_key_file supplement Env and MasterKey when Env omits
	// them (CladeFS.app keeps token in cladefsd.toml and strips CLADEFSD_TOKEN
	// from secrets/cladefsd.env).
	Config string `json:"config,omitempty"`
}

// DefaultFiles are the files a Linux host's cladefsd.service runs with
// (EnvironmentFile= and LoadCredential=master-key:), on every host hotbed
// runs on, installed by hand or by a cloud node's first boot.
var DefaultFiles = Files{Env: "/etc/cladefs/cladefsd.env", MasterKey: "/etc/cladefs/master-key"}

// TOMLInfo holds the subset of cladefsd.toml fields hotbed inspects.
type TOMLInfo struct {
	BucketURL     string
	Token         string
	MasterKeyFile string
}

// ParseTOML extracts [bucket].url, [daemon].token, and [kms].master_key_file
// from a cladefsd.toml document.
func ParseTOML(text string) TOMLInfo {
	var info TOMLInfo
	section := ""
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if strings.HasPrefix(line, "[[") {
				section = ""
				continue
			}
			if end := strings.IndexByte(line, ']'); end > 1 {
				section = strings.TrimSpace(line[1:end])
			} else {
				section = ""
			}
			continue
		}
		key, rawVal, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		switch section {
		case "bucket":
			if key == "url" {
				if v, ok := parseTOMLString(rawVal); ok {
					info.BucketURL = v
				}
			}
		case "daemon":
			if key == "token" {
				if v, ok := parseTOMLUint(rawVal); ok {
					info.Token = v
				}
			}
		case "kms":
			if key == "master_key_file" {
				if v, ok := parseTOMLString(rawVal); ok {
					info.MasterKeyFile = v
				}
			}
		}
	}
	return info
}

func parseTOMLUint(raw string) (string, bool) {
	if i := strings.IndexByte(raw, '#'); i >= 0 {
		raw = raw[:i]
	}
	s := strings.ReplaceAll(strings.TrimSpace(raw), "_", "")
	if s == "" {
		return "", false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return "", false
	}
	return strconv.FormatUint(n, 10), true
}

func parseTOMLString(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if len(s) < 2 {
		return "", false
	}
	if s[0] == '\'' {
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", false
		}
		return s[1 : 1+end], true
	}
	if s[0] != '"' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '"':
			return b.String(), true
		case '\\':
			i++
			if i >= len(s) {
				return "", false
			}
			switch s[i] {
			case '"', '\\':
				b.WriteByte(s[i])
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'u':
				if i+4 >= len(s) {
					return "", false
				}
				v, err := strconv.ParseUint(s[i+1:i+5], 16, 32)
				if err != nil {
					return "", false
				}
				b.WriteRune(rune(v))
				i += 4
			case 'U':
				if i+8 >= len(s) {
					return "", false
				}
				v, err := strconv.ParseUint(s[i+1:i+9], 16, 32)
				if err != nil {
					return "", false
				}
				b.WriteRune(rune(v))
				i += 8
			default:
				return "", false
			}
		default:
			b.WriteByte(s[i])
		}
	}
	return "", false
}

// Read reads the secrets kept in f. When f.Config is set, [bucket].url,
// [daemon].token, and [kms].master_key_file from that cladefsd.toml fill in
// fields omitted from f.Env / f.MasterKey.
func (f Files) Read() (Secrets, error) {
	var tomlInfo TOMLInfo
	if f.Config != "" {
		cfgBytes, err := os.ReadFile(f.Config)
		if err != nil {
			return Secrets{}, err
		}
		tomlInfo = ParseTOML(string(cfgBytes))
	}
	var envText string
	if f.Env != "" {
		raw, err := os.ReadFile(f.Env)
		if err != nil {
			if !(f.Config != "" && errors.Is(err, fs.ErrNotExist)) {
				return Secrets{}, err
			}
		} else {
			envText = string(raw)
		}
	}
	if f.Config != "" {
		parsed, err := ParseEnv(envText)
		if err != nil {
			return Secrets{}, err
		}
		var extra strings.Builder
		if envText != "" && !strings.HasSuffix(envText, "\n") {
			extra.WriteByte('\n')
		}
		if parsed.Get("CLADEFSD_BUCKET") == "" && tomlInfo.BucketURL != "" {
			fmt.Fprintf(&extra, "CLADEFSD_BUCKET=%s\n", tomlInfo.BucketURL)
		}
		if parsed.Get("CLADEFSD_TOKEN") == "" && tomlInfo.Token != "" {
			fmt.Fprintf(&extra, "CLADEFSD_TOKEN=%s\n", tomlInfo.Token)
		}
		envText += extra.String()
	}
	masterKeyPath := f.MasterKey
	if masterKeyPath == "" {
		masterKeyPath = tomlInfo.MasterKeyFile
	}
	key, err := os.ReadFile(masterKeyPath)
	if err != nil {
		return Secrets{}, err
	}
	return Secrets{Env: envText, MasterKey: key}, nil
}

// Write replaces the files with s, each atomically: a reader sees the old
// file or the new one. A file there keeps its mode and owner; a new one is
// its owner's alone. The environment file ends in a newline, as systemd
// wants one. If a sibling cladefs.toml exists beside f.Env (Linux hosts running
// `cladefsd --config /etc/cladefs/cladefs.toml`), its `[bucket].url` is updated
// atomically to match `CLADEFSD_BUCKET` in s.Env.
func (f Files) Write(s Secrets) error {
	if strings.TrimSpace(s.Env) == "" || len(s.MasterKey) == 0 {
		return errors.New("empty cladefs secrets")
	}
	env := s.Env
	if !strings.HasSuffix(env, "\n") {
		env += "\n"
	}
	if err := writeLike(f.Env, []byte(env)); err != nil {
		return err
	}
	if err := writeLike(f.MasterKey, s.MasterKey); err != nil {
		return err
	}
	if parsed, err := ParseEnv(env); err == nil {
		if bucket := parsed.Get("CLADEFSD_BUCKET"); bucket != "" {
			if err := syncSiblingTOML(filepath.Join(filepath.Dir(f.Env), "cladefs.toml"), bucket); err != nil {
				return err
			}
		}
	}
	return nil
}

// syncSiblingTOML updates the `url = ...` key inside the `[bucket]` table of
// path if path already exists on disk.
func syncSiblingTOML(path, bucketURL string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	updated := replaceBucketURLInTOML(string(raw), bucketURL)
	if updated == string(raw) {
		return nil
	}
	return writeLike(path, []byte(updated))
}

func replaceBucketURLInTOML(text, bucketURL string) string {
	lines := strings.Split(text, "\n")
	inBucket := false
	replaced := false
	quoted := fmt.Sprintf("%q", bucketURL)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			inBucket = trimmed == "[bucket]"
			continue
		}
		if !inBucket {
			continue
		}
		key, _, ok := strings.Cut(trimmed, "=")
		if ok && strings.TrimSpace(key) == "url" {
			lines[i] = "url = " + quoted
			replaced = true
			break
		}
	}
	if !replaced {
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		return text + "\n[bucket]\nurl = " + quoted + "\n"
	}
	return strings.Join(lines, "\n")
}

// writeLike replaces path with data, keeping the mode and owner of the file
// it replaces (0600 for a new one).
func writeLike(path string, data []byte) error {
	mode := fs.FileMode(0o600)
	uid, gid := -1, -1
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
		uid, gid = owner(st)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if uid >= 0 {
		if err := tmp.Chown(uid, gid); err != nil {
			tmp.Close()
			return err
		}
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
