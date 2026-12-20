package main

import (
	"flag"
	"fmt"
	"strconv"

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
	return ui.Run(cfgDir, newLogger(cfgDir, false), *show, 0)
}

// openVault asks for the password of a vault (the shortcut of a locked
// vault runs it): in the running client, or by starting one.
func openVault(cfgDir string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: gocd open-vault ID")
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return fmt.Errorf("bad vault ID %q", args[0])
	}
	if ui.SendOpenVault(cfgDir, id) == nil {
		return nil
	}
	return ui.Run(cfgDir, newLogger(cfgDir, false), "", id)
}
