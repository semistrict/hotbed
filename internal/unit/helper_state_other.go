//go:build !darwin

package unit

// HelperProcessState only inspects macOS helpers.
func HelperProcessState(int) (string, bool) { return "", false }
