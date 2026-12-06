package main

import (
	"bytes"
	"context"
	"io"
	"os"

	"github.com/outelier/core/cli"
	"github.com/outelier/outgit/internal/app"
)

var version = "devel"

func main() {
	product := &commandOutput{App: app.New(version), stdout: os.Stdout}
	os.Exit(cli.Run(context.Background(), os.Args[1:], cli.Streams{
		In:  os.Stdin,
		Out: product,
		Err: os.Stderr,
	}, product))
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
