//go:build linux || darwin

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bbockelm/htcondor-iri/internal/demo"
)

func init() {
	commands["demo"] = command{"run a throwaway Access Point, htcondor-iri and a demo login provider (demo token: a token)", runDemo}
}

func runDemo(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "token" {
		return runDemoToken(args[1:], stdout, stderr)
	}
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: htcondor-iri demo [-dir D] [-port P] [-listen ADDR] [-users alice,bob] [-admin alice] [-seed] [-htcondordb PATH]")
		fmt.Fprintln(stderr, "       htcondor-iri demo token -dir D [-user alice]")
		fmt.Fprintln(stderr)
		fs.PrintDefaults()
	}
	dir := fs.String("dir", "", "state directory, kept across runs (default: a temporary directory removed on exit)")
	port := fs.Int("port", 0, fmt.Sprintf("port of the web interface, API and issuer (default: the last run's, else %d)", demo.DefaultPort))
	listen := fs.String("listen", "", "an IP address to listen on besides loopback, such as 0.0.0.0 in a container (default: loopback only)")
	users := fs.String("users", "", "demo users, comma-separated (default: the last run's, else "+strings.Join(demo.DefaultUsers, ",")+")")
	admin := fs.String("admin", "", "the demo user who sees the admin views (default: the first user)")
	seed := fs.Bool("seed", false, "submit example jobs and filesystem tasks for each user once ready")
	htcondordb := fs.String("htcondordb", "", "the htcondordb binary (default: on PATH, else beside htcondor-iri)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fs.Usage()
		return 2
	}
	o := demo.Options{Dir: *dir, Port: *port, Listen: *listen, Admin: *admin, Seed: *seed, HTCondorDB: *htcondordb, Out: stdout}
	for u := range strings.SplitSeq(*users, ",") {
		if u = strings.TrimSpace(u); u != "" {
			o.Users = append(o.Users, u)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := demo.Run(ctx, o); err != nil {
		fmt.Fprintf(stderr, "htcondor-iri demo: %v\n", err)
		return 1
	}
	return 0
}

func runDemoToken(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("demo token", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "", "the running demo's state directory (required)")
	user := fs.String("user", "", "the demo user (default: the first)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: htcondor-iri demo token -dir D [-user alice]")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tok, err := demo.Token(ctx, *dir, *user)
	if err != nil {
		fmt.Fprintf(stderr, "htcondor-iri demo token: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, tok)
	return 0
}
