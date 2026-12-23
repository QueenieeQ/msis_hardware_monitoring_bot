// hwmon monitors remote machines: agents report to one master over TLS.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"hwmon/internal/agent"
	"hwmon/internal/collect"
	"hwmon/internal/link"
	"hwmon/internal/master"
)

const usage = `Usage:
  hwmon master      [-config /etc/hwmon/master.yaml]            run the master
  hwmon agent       [-config /etc/hwmon/agent.yaml]             run an agent
  hwmon status      [-config FILE] [-json] [MACHINE]            check all machines, or one in detail
  hwmon token       [-config MASTER.yaml] add [-operator] NAME  create a token (printed once)
  hwmon token       [-config MASTER.yaml] revoke NAME
  hwmon token       [-config MASTER.yaml] list
  hwmon join-code   [-config MASTER.yaml] [-new] [-code]        show the command that adds a device; -new cancels the old code
  hwmon join        [-config AGENT.yaml] CODE [NAME]            register this device (used by install-agent.sh)
  hwmon fingerprint [-config MASTER.yaml]                       show the certificate fingerprint
  hwmon probe       [-json]                                     read this machine's sensors once
`

func main() {
	log.SetFlags(log.LstdFlags)
	if os.Getenv("JOURNAL_STREAM") != "" {
		log.SetFlags(0) // the journal adds its own timestamps
	}
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "hwmon:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	def := "/etc/hwmon/master.yaml"
	switch cmd {
	case "agent", "join":
		def = "/etc/hwmon/agent.yaml"
	case "status":
		dir, _ := os.UserConfigDir()
		def = filepath.Join(dir, "hwmon", "client.yaml")
	}
	config := fs.String("config", def, "")
	asJSON := fs.Bool("json", false, "")
	renew := fs.Bool("new", false, "")
	codeOnly := fs.Bool("code", false, "")
	fs.Parse(args)

	switch cmd {
	case "agent":
		cfg, err := link.Load(*config)
		if err != nil {
			return err
		}
		return agent.Run(ctx, cfg)
	case "status":
		return status(ctx, *config, fs.Arg(0), *asJSON)
	case "join":
		if fs.NArg() < 1 || fs.NArg() > 2 {
			return errors.New("join needs a CODE and optionally a NAME")
		}
		name, err := link.Join(ctx, fs.Arg(0), fs.Arg(1), *config)
		if err == nil {
			fmt.Printf("Joined as %s.\n", name)
		}
		return err
	case "probe":
		s := collect.New(10 * time.Second).Fresh()
		if *asJSON {
			return printJSON(s)
		}
		fmt.Print(master.RenderSnapshot(s))
		return nil
	case "master", "token", "fingerprint", "join-code":
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	default:
		return fmt.Errorf("unknown command %q\n%s", cmd, usage)
	}

	cfg, err := master.LoadConfig(*config)
	if err != nil {
		return err
	}
	switch cmd {
	case "master":
		return master.Run(ctx, cfg)
	case "join-code":
		show := master.JoinCommand
		if *codeOnly {
			show = master.JoinCode
		}
		out, err := show(cfg, *renew)
		if err == nil {
			fmt.Println(out)
		}
		return err
	case "fingerprint":
		cert, err := master.Certificate(cfg)
		if err != nil {
			return err
		}
		fmt.Println(master.Fingerprint(cert))
		return nil
	}
	return token(cfg, fs.Args())
}

func token(cfg *master.Config, args []string) error {
	if len(args) == 0 {
		return errors.New("token needs add, revoke or list")
	}
	fs := flag.NewFlagSet("token "+args[0], flag.ExitOnError)
	operator := fs.Bool("operator", false, "")
	fs.Parse(args[1:])
	if args[0] != "list" && fs.NArg() != 1 {
		return fmt.Errorf("token %s needs exactly one NAME, after any options", args[0])
	}
	store, err := master.OpenStore(cfg.DataDir)
	if err != nil {
		return err
	}
	defer store.Close()
	switch args[0] {
	case "add":
		role := master.RoleAgent
		if *operator {
			role = master.RoleOperator
		}
		t, err := store.AddToken(fs.Arg(0), role)
		if err != nil {
			return err
		}
		fmt.Println(t)
		return nil
	case "revoke":
		return store.Revoke(fs.Arg(0))
	case "list":
		list, err := store.Tokens("")
		for _, t := range list {
			seen := ""
			if t.Role == master.RoleAgent {
				seen = "never connected"
				if !t.LastSeen.IsZero() {
					seen = "last seen " + t.LastSeen.Format("2006-01-02 15:04:05")
				}
			}
			fmt.Printf("%-24s %-9s %s\n", t.Name, t.Role, seen)
		}
		return err
	}
	return fmt.Errorf("unknown token command %q", args[0])
}

func status(ctx context.Context, config, machine string, asJSON bool) error {
	cfg, err := link.Load(config)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	client := cfg.HTTPClient()
	var resp *http.Response
	var problems []error
	for _, m := range cfg.Master {
		req, err := http.NewRequestWithContext(ctx, "GET", m+"/v1/status?machine="+url.QueryEscape(machine), nil)
		if err != nil {
			return err
		}
		req.Header = cfg.Header()
		if resp, err = client.Do(req); err == nil {
			break
		}
		problems = append(problems, err)
	}
	if resp == nil {
		return errors.Join(problems...)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
		return fmt.Errorf("master said: %s", strings.TrimSpace(string(msg)))
	}
	var rep master.Report
	if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
		return err
	}
	if asJSON {
		return printJSON(rep)
	}
	fmt.Println(rep.Text)
	return nil
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
