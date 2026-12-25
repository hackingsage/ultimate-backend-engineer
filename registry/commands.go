package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"text/tabwriter"
)

// The commands for people and scripts: find, forget and status.

func readPassword() string {
	return cmp.Or(os.Getenv("REGISTRY_READ_PASSWORD"), os.Getenv("REGISTRY_WRITE_PASSWORD"))
}

// find prints where the copies of a service are.
func find(ctx context.Context, out io.Writer, name string, one bool) error {
	if err := checkName(name); err != nil {
		return err
	}
	c, err := newClient(readPassword())
	if err != nil {
		return err
	}
	var a answer
	if _, err := c.call(ctx, "GET", "/v1/services/"+name+"?confirmed=true", "", &a); err != nil {
		var no refusal
		if errors.As(err, &no) {
			return err
		}
		a = answer{}
		if _, err := c.call(ctx, "GET", "/v1/services/"+name, "", &a); err != nil { // an old list is better than none
			return err
		}
		fmt.Fprintln(os.Stderr, "registry: the nodes have no leader now, so this list may be old")
	}
	if len(a.Copies) == 0 {
		return fmt.Errorf("no copy of %q is on the list. `registry status` shows all names. Start one with `registry run --name %s ...`", name, name)
	}
	if one {
		best := max(0, slices.IndexFunc(a.Copies, func(c copyOf) bool { return c.State == stateOK }))
		a.Copies = a.Copies[best : best+1]
	}
	for _, c := range a.Copies {
		fmt.Fprintln(out, c.URL)
	}
	return nil
}

// forget takes a copy off the list that can't sign off itself.
func forget(ctx context.Context, out io.Writer, name, id string) error {
	if err := errors.Join(checkName(name), checkID(id)); err != nil {
		return err
	}
	c, err := newClient(os.Getenv("REGISTRY_WRITE_PASSWORD"))
	if err != nil {
		return err
	}
	if err := c.signOff(ctx, name, id); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s %s isn't on the list now. If its `registry run` still works, it comes back within seconds.\n", name, id)
	return nil
}

// showStatus asks every node about itself, and then one of them about the services.
func showStatus(ctx context.Context, out io.Writer) error {
	c, err := newClient(readPassword())
	if err != nil {
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "NODE\tROLE\tTERM\tLAST ENTRY")
	answered := false
	var last error
	for _, addr := range c.addrs {
		var s status
		if _, err := c.ask(ctx, addr, "GET", "/v1/status", "", &s); err != nil {
			last = err
			fmt.Fprintf(table, "%s\t%v\n", addr, err)
			continue
		}
		answered = true
		role := "follows"
		switch {
		case s.Waiting != "":
			role = "waits for " + s.Waiting
		case s.Leader == nil || !s.InTouch:
			role = "has no leader"
		case *s.Leader == s.Node:
			role = "leads"
		}
		fmt.Fprintf(table, "%s\t%s\t%d\t%d\n", addr, role, s.Term, s.Applied)
	}
	table.Flush()
	if !answered {
		return fmt.Errorf("no node told us how it is (%w). Do they run, and is REGISTRY_ADDRESSES right?", last)
	}
	return showServices(ctx, out, c)
}

// showServices shows how many copies there are, and which of them are unsure: `forget` needs their ids.
func showServices(ctx context.Context, out io.Writer, c *client) error {
	var all struct{ Services []count }
	if _, err := c.call(ctx, "GET", "/v1/services", "", &all); err != nil {
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	defer table.Flush()
	fmt.Fprintln(table, "\nSERVICE\tOK\tUNSURE")
	for _, s := range all.Services {
		fmt.Fprintf(table, "%s\t%d\t%d\n", s.Service, s.OK, s.Unsure)
		if s.Unsure == 0 {
			continue
		}
		var a answer
		if _, err := c.call(ctx, "GET", "/v1/services/"+s.Service, "", &a); err != nil {
			return err
		}
		for _, copy := range a.Copies {
			if copy.State == stateUnsure {
				fmt.Fprintf(table, "  unsure: %s %s\n", copy.ID, copy.URL)
			}
		}
	}
	return nil
}
