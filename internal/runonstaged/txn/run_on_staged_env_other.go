//go:build !windows

package txn

// envKeyEqual compares environment variable names using the platform's key
// semantics. Unix environment names are case-sensitive.
func envKeyEqual(left, right string) bool {
	return left == right
}
