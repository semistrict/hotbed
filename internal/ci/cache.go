package ci

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Use the worker cache only in controller-selected disposable VMs. Bazel
// fingerprints individual actions (including transitive inputs), so a source
// change can reuse compilation even when the enclosing CI job has to run.
func (jr *jobRunner) configureBuildCache() error {
	endpoint := os.Getenv("HOTBED_CI_CACHE_URL")
	if endpoint == "" {
		return nil
	}
	jr.masker.Add(endpoint)
	jr.masker.Add(filepath.Base(strings.TrimSuffix(endpoint, "/cache")))
	home := stepHomeDir(jr.jobEnv)
	if home == "" {
		return fmt.Errorf("missing HOME")
	}
	rc := filepath.Join(home, ".bazelrc")
	// A runner with explicit user configuration owns that configuration.
	f, err := os.OpenFile(rc, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if os.IsExist(err) {
		jr.printf("[hotbed/ci/cache] keeping existing user .bazelrc\n")
		return nil
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "build --remote_cache=%s\nbuild --remote_download_toplevel\nbuild --experimental_remote_cache_eviction_retries=5\n", endpoint)
	cerr := f.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	jr.printf("[hotbed/ci/cache] worker Bazel action cache enabled\n")
	return nil
}
