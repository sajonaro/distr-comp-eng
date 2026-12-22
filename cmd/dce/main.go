// Command dce is the DCE command line: submit and follow runs, fetch their output files.
//
//	dce run dagrun.yaml            submit, follow, then download the results to ./results/<run>/
//	dce submit dagrun.yaml         submit only; prints the run name
//	dce ls                         runs, newest first
//	dce status RUN | dce watch RUN every task, attempts, failures
//	dce get RUN [TASK]             download a task's files (default: the final tasks')
//	dce files RUN TASK | dce cat RUN TASK FILE
//	dce cancel RUN | dce resume RUN
//
// The driver's address comes from DCE_URL (default http://localhost:18080, the kind setup).
package main

import (
	"cmp"
	"context"
	"os"
	"os/signal"

	"github.com/sajonaro/distr-comp-eng/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := cli.Main(ctx, cmp.Or(os.Getenv("DCE_URL"), cli.DefaultURL), os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
