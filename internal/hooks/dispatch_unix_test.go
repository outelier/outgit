//go:build unix

package hooks

import (
	"context"
	"testing"

	"github.com/outelier/core/cli"
	"github.com/outelier/outgit/internal/config"
)

func TestNativeHookDispatchMapsPOSIXSignalStatus(t *testing.T) {
	t.Setenv(helperFlag, "1")
	cfg := config.Config{Version: 1, Hooks: config.Hooks{"pre-commit": {helperCommand("signal")}}}
	status, err := DispatchNative(context.Background(), cfg, "pre-commit", nil, "", cli.Streams{})
	if err != nil || status != 128+15 {
		t.Fatalf("DispatchNative() = %d, %v, want %d", status, err, 128+15)
	}
}
