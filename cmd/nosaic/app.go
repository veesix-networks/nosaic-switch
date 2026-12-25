// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/salvaged-silicon/nosaic-switch/internal/appenv"
)

const appUsage = `usage: nosaic app <command>

  install <manifest.yml> <image.tar>   install an application from an OCI image archive
  update <manifest.yml> <image.tar>    replace it with a new version; one that does not
                                       start is rolled back
  rollback <name>                      return to the version before the last update
  uninstall <name>                     stop it and remove it and its storage
  start <name>                         run it, now and at every boot
  stop <name>                          stop it, and leave it stopped at boot
  list                                 every application and its state
  logs <name>                          what it last printed
  pack <dir> <image.tar> <arch> <command>...
                                       make an OCI image archive from a root filesystem
  env                                  what this switch can host with
  pool [size]                          the memory every application together may use

docs/apps.md says what a manifest holds.
`

// appCmd is the hosted-application commands (internal/appenv).
func appCmd(args []string) error {
	usage := errors.New(strings.TrimRight(appUsage, "\n"))
	if len(args) == 0 {
		return usage
	}
	need := func(n int) bool { return len(args) == n+1 }
	ask := func(r appenv.Request) error {
		reply, err := appenv.Call(r)
		if err != nil {
			return err
		}
		if reply.Note != "" {
			fmt.Println(reply.Note)
		}
		return nil
	}
	switch args[0] {
	case "install":
		if !need(2) {
			return usage
		}
		m, err := appenv.Install(args[1], args[2])
		if err != nil {
			return err
		}
		fmt.Printf("%s %s installed and idle: memory %s, storage %s, network %s, sockets %s\n", m.Name, m.Version,
			m.Limits.Memory, orNone(m.Limits.Storage), m.Grants.Network, orNone(strings.Join(m.Grants.Sockets, ",")))
	case "update":
		if !need(2) {
			return usage
		}
		m, id, err := appenv.Stage(args[1], args[2])
		if err != nil {
			return err
		}
		return ask(appenv.Request{Op: "update", Name: m.Name, ID: id})
	case "rollback", "uninstall", "start", "stop":
		if !need(1) {
			return usage
		}
		return ask(appenv.Request{Op: args[0], Name: args[1]})
	case "list":
		reply, err := appenv.Call(appenv.Request{Op: "status"})
		if err != nil {
			return err
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tVERSION\tREQUESTED\tSTATE\tMEMORY\tLIMIT\tTASKS\tRESTARTS\tSTORAGE\tNETWORK\tSOCKETS")
		for _, u := range reply.Units {
			now := "-"
			if u.State == "Active" {
				now = fmt.Sprintf("%.1fM", float64(u.MemoryNow)/(1<<20))
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s\n", u.Name, u.Version, u.Requested, u.State,
				now, u.Memory, u.Tasks, u.Restarts, orNone(u.Storage), u.Network, orNone(strings.Join(u.Sockets, ",")))
		}
		w.Flush()
		for _, u := range reply.Units {
			if u.State == "Backoff" && u.LastExit != "" {
				fmt.Printf("\n%s is not staying up: %s\n", u.Name, u.LastExit)
			}
		}
	case "logs":
		if !need(1) {
			return usage
		}
		b, err := os.ReadFile(filepath.Join(appenv.Root(), filepath.Base(args[1]), "log"))
		if err != nil {
			return fmt.Errorf("%s has printed nothing", args[1])
		}
		lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		if len(lines) > 50 {
			lines = lines[len(lines)-50:]
		}
		fmt.Println(strings.Join(lines, "\n"))
	case "env":
		e, err := appenv.Prepare()
		if err != nil {
			return err
		}
		fmt.Printf("runtime      %s\n", orNone(e.Runtime))
		fmt.Printf("controllers  %s\n", strings.Join(e.Controllers, " "))
		fmt.Printf("pool memory  %.0fM for every application together\n", float64(e.PoolMemory)/(1<<20))
		fmt.Printf("store        %s\n", appenv.Root())
		if len(e.Missing) > 0 {
			fmt.Printf("hosting      not supported: this switch lacks %s\n", strings.Join(e.Missing, ", "))
		} else {
			fmt.Println("hosting      supported")
		}
	case "pool":
		if need(0) {
			fmt.Printf("%.0fM\n", float64(appenv.PoolMemory())/(1<<20))
			return nil
		}
		if !need(1) {
			return usage
		}
		if err := appenv.SetPool(args[1]); err != nil {
			return err
		}
		return ask(appenv.Request{Op: "pool"})
	case "pack":
		// pack <rootfs-dir> <image.tar> <arch> <command>...
		if len(args) < 5 {
			return usage
		}
		return appenv.Pack(args[1], args[2], args[3], args[4:])
	case "bind-vrf":
		// Not an operator's command: LXC's hook for a unit granted a
		// VRF, run before the unit's first process.
		if !need(2) {
			return usage
		}
		return appenv.BindVRF(args[1], args[2])
	case "supervise":
		// The apps service, not an operator's command.
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer cancel()
		return appenv.Supervise(ctx, func(f string, a ...any) { fmt.Printf("apps: "+f+"\n", a...) })
	default:
		return usage
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
