package main

import (
	"flag"

	"go-clouddrive/internal/client/ui"
)

func runGUI(cfgDir string, args []string) error {
	fs := flag.NewFlagSet("gui", flag.ExitOnError)
	show := fs.String("show", "", "open a window at start: login, history, perf or settings")
	fs.Parse(args)
	return ui.Run(cfgDir, newLogger(cfgDir, false), *show)
}
