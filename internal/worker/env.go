package worker

import (
	"strings"

	"github.com/semistrict/hotbed/internal/api"
)

// ValidateEnv refuses an environment entry that is not KEY=VALUE with a
// key: one with no '=' is most often a value cut from its key, which the
// command would otherwise run without, unseen.
func ValidateEnv(env []string) error {
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); !ok || k == "" {
			return api.Errorf(api.CodeInvalidArgs, "invalid --env %q: want KEY=VALUE", kv).
				WithSuggestion("give each variable its own --env KEY=VALUE; the value is taken whole, commas and all")
		}
	}
	return nil
}
