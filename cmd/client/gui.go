package main

import (
	"flag"

	"go-clouddrive/internal/client/config"
	"go-clouddrive/internal/client/ui"
)

func runGUI(cfgDir string, args []string) error {
	fs := flag.NewFlagSet("gui", flag.ExitOnError)
	show := fs.String("show", "", "open a window at start: login, history, perf or settings")
	server := fs.String("server", "", "server URL for the sign-in form; only used if none is set yet (the install scripts pass it)")
	fs.Parse(args)
	if *server != "" {
		cfg, err := config.Load(cfgDir)
		if err != nil {
			return err
		}
		if cfg.ServerURL == "" {
			cfg.ServerURL = *server
			if err := cfg.Save(); err != nil {
				return err
			}
		}
	}
	return ui.Run(cfgDir, newLogger(cfgDir, false), *show)
}
