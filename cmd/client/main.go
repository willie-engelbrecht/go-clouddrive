// Command gocd is the Go-CloudDrive client.
//
//	gocd                      start the tray application (default)
//	gocd run --headless       sync without a user interface
//	gocd login --server URL --user NAME --token TOKEN [--sync-dir DIR] [--trust-cert]
//	gocd logout
//	gocd change-passphrase [--reencrypt]
//	gocd recovery-key         create a new recovery key
//	gocd open-vault ID        ask for a vault's password (its shortcut runs this)
//	gocd status
//
// The encryption passphrase is asked on the terminal, or taken from the
// GOCD_PASSPHRASE environment variable.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"go-clouddrive/internal/client/config"
	"go-clouddrive/internal/client/core"
)

func main() {
	cfgDir := config.DefaultDir()
	args := os.Args[1:]
	// Global flag, accepted before the command.
	if len(args) >= 2 && (args[0] == "--config-dir" || args[0] == "-config-dir") {
		cfgDir, args = args[1], args[2:]
	}
	cmd := "gui"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "gui":
		err = runGUI(cfgDir, args)
	case "open-vault":
		err = openVault(cfgDir, args)
	case "run":
		err = runHeadless(cfgDir, args)
	case "login":
		err = login(cfgDir, args)
	case "logout":
		err = logout(cfgDir)
	case "status":
		err = status(cfgDir)
	case "change-passphrase":
		err = changePassphrase(cfgDir, args)
	case "recovery-key":
		err = recoveryKey(cfgDir)
	default:
		err = fmt.Errorf("unknown command %q (gui, run, login, logout, status, change-passphrase, recovery-key, open-vault)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func newLogger(cfgDir string, alsoStderr bool) *slog.Logger {
	os.MkdirAll(cfgDir, 0o700)
	var w io.Writer = io.Discard
	if f, err := os.OpenFile(filepath.Join(cfgDir, "client.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		w = f
	}
	if alsoStderr {
		w = io.MultiWriter(w, os.Stderr)
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func runHeadless(cfgDir string, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	fs.Bool("headless", true, "run without user interface")
	fs.Parse(args)
	log := newLogger(cfgDir, true)
	c, err := core.Open(cfgDir, log)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.Start(); err != nil {
		return err
	}
	var last string
	c.OnStatus = func(s core.Status) {
		line := fmt.Sprintf("status: %s queued=%d running=%d", s.State, s.Queued, s.Running)
		if line != last {
			log.Info(line)
			last = line
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Notice passphrase changes made on other devices; a new key is
	// unlocked with GOCD_PASSPHRASE or a terminal prompt.
	p := &termPrompter{in: bufio.NewReader(os.Stdin)}
	warned := ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(30 * time.Second):
		}
		req, err := c.CheckKeys(ctx, p)
		if err != nil {
			log.Warn("check encryption keys", "err", err)
		} else if req != warned {
			warned = req
			if req == "reencrypt" {
				log.Warn("your administrator asked for a new encryption passphrase: run gocd change-passphrase --reencrypt")
			} else if req != "" {
				log.Warn("your administrator asked for a new encryption passphrase: run gocd change-passphrase")
			}
		}
	}
}

// termPrompter asks questions on the terminal.
type termPrompter struct {
	trust bool
	in    *bufio.Reader
}

func (p *termPrompter) TrustCertificate(fp string, changed bool) bool {
	if p.trust {
		return true
	}
	if changed {
		fmt.Print("The server's certificate has changed since this computer last connected.\n")
	} else {
		fmt.Print("The server's certificate is not signed by a known authority.\n")
	}
	fmt.Printf("SHA-256 fingerprint: %s\nTrust it? [y/N] ", fp)
	line, _ := p.in.ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y")
}

func (p *termPrompter) read(prompt string) (string, error) {
	if v := os.Getenv("GOCD_PASSPHRASE"); v != "" {
		return v, nil
	}
	fmt.Print(prompt)
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return string(b), err
	}
	line, err := p.in.ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}

func (p *termPrompter) NewPassphrase() (string, error) {
	fmt.Println("This account has no encryption key yet. Choose a passphrase; every device needs it,")
	fmt.Println("and your files cannot be recovered without it.")
	for {
		a, err := p.read("New passphrase (min. 8 characters): ")
		if err != nil {
			return "", err
		}
		if len(a) < 8 {
			if os.Getenv("GOCD_PASSPHRASE") != "" {
				return "", fmt.Errorf("GOCD_PASSPHRASE is too short")
			}
			fmt.Println("Too short.")
			continue
		}
		if os.Getenv("GOCD_PASSPHRASE") != "" {
			return a, nil
		}
		b, err := p.read("Repeat passphrase: ")
		if err != nil {
			return "", err
		}
		if a == b {
			return a, nil
		}
		fmt.Println("The passphrases differ.")
	}
}

func (p *termPrompter) ShowRecoveryKey(key string) {
	fmt.Println()
	fmt.Println("Your recovery key (shown only now; store it somewhere safe, e.g. print it):")
	fmt.Println()
	fmt.Println("    " + key)
	fmt.Println()
	fmt.Println("If you forget your passphrase, enter this key where the passphrase is asked.")
	fmt.Println()
}

func (p *termPrompter) Passphrase(retry bool) (string, error) {
	if retry {
		if os.Getenv("GOCD_PASSPHRASE") != "" {
			return "", fmt.Errorf("GOCD_PASSPHRASE is wrong")
		}
		fmt.Println("Wrong passphrase.")
	}
	return p.read("Encryption passphrase: ")
}

func login(cfgDir string, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	server := fs.String("server", "", "server URL, e.g. https://cloud.example.com:8443")
	user := fs.String("user", "", "username")
	token := fs.String("token", "", "login token from the admin web UI")
	syncDir := fs.String("sync-dir", "", "local folder to sync (default ~/GoCloudDrive)")
	trust := fs.Bool("trust-cert", false, "trust the server's certificate without asking (self-signed)")
	fs.Parse(args)
	if *server == "" || *user == "" || *token == "" {
		return fmt.Errorf("--server, --user and --token are required")
	}
	c, err := core.Open(cfgDir, newLogger(cfgDir, false))
	if err != nil {
		return err
	}
	defer c.Close()
	if *syncDir != "" {
		abs, err := filepath.Abs(*syncDir)
		if err != nil {
			return err
		}
		c.Cfg.SyncDir = abs
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := c.Login(ctx, *server, *user, *token, &termPrompter{trust: *trust, in: bufio.NewReader(os.Stdin)}); err != nil {
		return err
	}
	fmt.Printf("Signed in as %s. Sync folder: %s\n", c.Cfg.Username, c.Cfg.SyncDir)
	return nil
}

func logout(cfgDir string) error {
	c, err := core.Open(cfgDir, newLogger(cfgDir, false))
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.Logout(context.Background()); err != nil {
		return err
	}
	fmt.Println("Signed out. Local files were kept.")
	return nil
}

func status(cfgDir string) error {
	c, err := core.Open(cfgDir, newLogger(cfgDir, false))
	if err != nil {
		return err
	}
	defer c.Close()
	s := c.Status()
	fmt.Printf("Server:      %s\nUser:        %s\nSigned in:   %v\nSync folder: %s\n", c.Cfg.ServerURL, c.Cfg.Username, s.LoggedIn, c.Cfg.SyncDir)
	fmt.Printf("Uploaded:    %d bytes\nDownloaded:  %d bytes\n", c.Stats.TotalUp.Load(), c.Stats.TotalDown.Load())
	return nil
}

func changePassphrase(cfgDir string, args []string) error {
	fs := flag.NewFlagSet("change-passphrase", flag.ExitOnError)
	reencrypt := fs.Bool("reencrypt", false, "also re-encrypt every file with new keys (done in the background while syncing)")
	fs.Parse(args)
	c, err := core.Open(cfgDir, newLogger(cfgDir, false))
	if err != nil {
		return err
	}
	defer c.Close()
	if !c.LoggedIn() {
		return core.ErrNotLoggedIn
	}
	p := &termPrompter{in: bufio.NewReader(os.Stdin)}
	var pass string
	for {
		a, err := p.read("New passphrase (min. 8 characters): ")
		if err != nil {
			return err
		}
		if os.Getenv("GOCD_PASSPHRASE") != "" {
			pass = a
			break
		}
		b, err := p.read("Repeat passphrase: ")
		if err != nil {
			return err
		}
		if a == b {
			pass = a
			break
		}
		fmt.Println("The passphrases differ.")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	recovery, err := c.ChangePassphrase(ctx, p, pass, *reencrypt)
	if err != nil {
		return err
	}
	fmt.Println("Encryption passphrase changed. Use the new one on your other devices.")
	p.ShowRecoveryKey(recovery)
	if *reencrypt {
		fmt.Println("Files are re-encrypted in the background by a running client (gocd run, or the tray app).")
	}
	return nil
}

func recoveryKey(cfgDir string) error {
	c, err := core.Open(cfgDir, newLogger(cfgDir, false))
	if err != nil {
		return err
	}
	defer c.Close()
	if !c.LoggedIn() {
		return core.ErrNotLoggedIn
	}
	p := &termPrompter{in: bufio.NewReader(os.Stdin)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	key, err := c.CreateRecoveryKey(ctx, p)
	if err != nil {
		return err
	}
	fmt.Println("New recovery key created; the previous one no longer works.")
	p.ShowRecoveryKey(key)
	return nil
}
