package main

import (
	"bytes"
	"context"
	"io"
	"os"

	"github.com/outelier/core/cli"
	"github.com/outelier/outgit/internal/app"
	"github.com/outelier/outgit/internal/config"
)

var version = "devel"

func main() {
	if name, args, ok := installedHookInvocation(os.Args[1:]); ok {
		os.Exit(app.RunInstalledHook(context.Background(), name, args, cli.Streams{
			In:  os.Stdin,
			Out: os.Stdout,
			Err: os.Stderr,
		}))
	}
	product := &commandOutput{App: app.New(version), stdout: os.Stdout}
	os.Exit(cli.Run(context.Background(), os.Args[1:], cli.Streams{
		In:  os.Stdin,
		Out: product,
		Err: os.Stderr,
	}, product))
}

// installedHookInvocation recognizes only the exact wrapper prefix. There is no
// separate internal shape: the one post-commit wrapper owns both roles, and
// malformed names keep their existing usage error through cli.Run.
func installedHookInvocation(args []string) (string, []string, bool) {
	if len(args) < 4 || args[0] != "--" || args[1] != "hooks" || args[2] != "run" {
		return "", nil, false
	}
	if !config.IsHookName(args[3]) {
		return "", nil, false
	}
	return args[3], args[4:], true
}

// Core supplies a default JSON null for a successful command with no result.
// Dispatch is a stream-only command; suppress that envelope without re-parsing flags.
type commandOutput struct {
	cli.App
	stdout   io.Writer
	streamed bool
}

func (c *commandOutput) Run(ctx context.Context, inv cli.Invocation) error {
	if inv.JSON && len(inv.Args) > 0 && (inv.Args[0] == "run-on-staged" || inv.Args[0] == "recover") {
		c.streamed = true
		var output bytes.Buffer
		inv.Streams.Out = &output
		err := c.App.Run(ctx, inv)
		if output.Len() == 0 {
			return err
		}
		if _, writeErr := c.stdout.Write(output.Bytes()); writeErr != nil {
			return writeErr
		}
		return err
	}
	c.streamed = inv.JSON && len(inv.Args) >= 2 && inv.Args[0] == "hooks" && inv.Args[1] == "run"
	return c.App.Run(ctx, inv)
}

func (c *commandOutput) Write(data []byte) (int, error) {
	if c.streamed {
		return len(data), nil
	}
	return c.stdout.Write(data)
}
