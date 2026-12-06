//go:build windows

package txn

import "strings"

// envKeyEqual compares environment variable names using the platform's key
// semantics. Windows environment names are case-insensitive.
func envKeyEqual(left, right string) bool {
	return strings.EqualFold(left, right)
}
