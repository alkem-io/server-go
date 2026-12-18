// Command importer is the offline legacy importer: it reads a disposable f155 restore (deploy/import) and never
// runs inside, or is imported by, the core.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/alkem-io/server-go/cmd/importer/actors"
	"github.com/alkem-io/server-go/cmd/importer/files"
	"github.com/alkem-io/server-go/internal/config"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: importer import|stage-document-snapshots [flags]")
	}
	switch args[0] {
	case "import":
		inputs, err := config.OpenInputs("core")
		if err != nil {
			return err
		}
		inbox, err := inputs.Inbox()
		if err != nil {
			return err
		}
		return actors.Command(ctx, args[1:], out, inputs.String("KRATOS_DATABASE_URL", ""), func(dependencies actors.Inputs) []actors.Family {
			return registeredFamilies(dependencies, inputs.Shared.PlatformTimezone, inbox)
		})
	case "stage-document-snapshots":
		return files.StageSnapshotsCommand(ctx, args[1:], out)
	default:
		return fmt.Errorf("unknown subcommand %q (usage: importer import|stage-document-snapshots [flags])", args[0])
	}
}
