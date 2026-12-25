package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/shuntman/shuntman/internal/order"
)

// cmdOrder prints the machine order kept on this machine, or keeps the one it
// is given; the running pool publishes it. It asks neither the pool nor GitHub.
func cmdOrder(args []string, stdout, stderr io.Writer, svc services) int {
	fs := flag.NewFlagSet("order", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	none := fs.Bool("clear", false, "keep no order")
	if err := fs.Parse(args); err != nil {
		return usageError(stderr, err.Error())
	}
	names := fs.Args()
	if *none && len(names) > 0 {
		return usageError(stderr, "order takes machines or --clear, not both")
	}
	if err := order.Check(names); err != nil {
		return usageError(stderr, "order: "+err.Error())
	}
	dir := svc.stateDir()
	if dir == "" {
		_, _ = fmt.Fprintln(stderr, "shuntman: the home directory is unknown, and the machine order is kept in it")
		return exitError
	}
	var o order.Order
	var err error
	if *none || len(names) > 0 {
		o, err = order.Store(dir, names, svc.now())
	} else {
		o, err = order.Load(dir, svc.now())
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "shuntman: %v\n", err)
		return exitError
	}
	for _, m := range o.Machines {
		_, _ = fmt.Fprintln(stdout, m)
	}
	return exitOK
}
