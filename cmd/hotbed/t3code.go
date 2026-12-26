package main

import (
	"context"
	"fmt"
	"net/url"

	"github.com/semistrict/hotbed/internal/api"
	"github.com/semistrict/hotbed/internal/t3bridge"
)

// t3codeThreadURL is the link T3 Code gives threadID, for the cockpit to
// open the thread by, read with the T3 Code CLI that T3 Code names in its
// agents' environment (T3CODE_CLI_PATH); "" outside T3 Code. The link is
// T3 Code's to make (its host and path are its own), so hotbed never builds
// one. A session needs no link, so one T3 Code cannot give is a warning,
// not a failure.
func (d deps) t3codeThreadURL(ctx context.Context, threadID string) string {
	link, warning := fetchT3CodeThreadURL(ctx, d.env("T3CODE_CLI_PATH"), threadID)
	if warning != "" {
		fmt.Fprint(d.stderr, warning)
	}
	return link
}

func fetchT3CodeThreadURL(ctx context.Context, bin, threadID string) (string, string) {
	if threadID == "" || bin == "" {
		return "", ""
	}
	st, err := (&t3bridge.CLIClient{Binary: bin}).ThreadStatus(ctx, threadID)
	switch {
	case err != nil:
		return "", fmt.Sprintf("hotbed: the cockpit will not link to T3 Code thread %s: %v\n", threadID, err)
	case !st.Exists:
		return "", fmt.Sprintf("hotbed: the cockpit will not link to T3 Code thread %s: the T3 Code server here (%s) has no such thread\n", threadID, bin)
	case st.Link == "":
		return "", fmt.Sprintf("hotbed: the cockpit will not link to T3 Code thread %s: %s thread show gave no link\n", threadID, bin)
	case !isHTTPS(st.Link):
		// The controller takes only an https link (the cockpit puts it in an
		// href); sending another would fail the session's start.
		return "", fmt.Sprintf("hotbed: the cockpit will not link to T3 Code thread %s: its link %q is not an https URL\n", threadID, st.Link)
	}
	return st.Link, ""
}

// checkT3Project fails unless dir is a project of this machine's T3 Code,
// which T3 Code's agents can ask (T3CODE_CLI_PATH). Elsewhere it says that it
// did not check.
func (d deps) checkT3Project(ctx context.Context, dir string) error {
	bin := d.env("T3CODE_CLI_PATH")
	if bin == "" {
		fmt.Fprintf(d.stderr, "hotbed: not checked that %s is a T3 Code project, as this is no T3 Code thread; hotbed on-failure launch tries the watch out\n", dir)
		return nil
	}
	if err := (&t3bridge.CLIClient{Binary: bin}).CheckProject(ctx, dir); err != nil {
		return api.Errorf(api.CodeInvalidArgs, "T3 Code could start no thread in %s: %v", dir, err).
			WithSuggestion("t3 project add " + dir + ", or pass --dir with a folder T3 Code has as a project")
	}
	return nil
}

func isHTTPS(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != ""
}
