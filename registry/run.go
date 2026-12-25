package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// `registry run` starts a program and keeps it on the list.

type runSettings struct {
	name, url, ready string
	cmd              *exec.Cmd
	client           *client
	signals          <-chan os.Signal // what run is told
	log              *slog.Logger

	reportEvery time.Duration
	retryEvery  time.Duration // after a failure
	goodbye     time.Duration // so long we try to sign off while the program waits to be stopped
	lastTry     time.Duration // and so long once it has ended: the nodes may have to choose a new leader first, which takes a few seconds
	spread      time.Duration // between the sign-off and stopping the program, so that the news gets around
	late        time.Duration // so long, a register that got no answer may still take effect
}

const runUsage = "registry run --name ledger --url http://127.0.0.1:8081 [--ready /readyz] -- program arguments..."

// parseRun reads the command line and the environment.
func parseRun(args []string) (runSettings, error) {
	s := runSettings{log: slog.New(slog.NewTextHandler(os.Stderr, nil)), reportEvery: 5 * time.Second, retryEvery: time.Second,
		goodbye: 3 * time.Second, lastTry: 8 * time.Second, spread: 2 * time.Second, late: changeLimit + time.Second}
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	flags.SetOutput(io.Discard) // the error says it all
	flags.StringVar(&s.name, "name", "", "")
	flags.StringVar(&s.url, "url", "", "")
	flags.StringVar(&s.ready, "ready", "", "")
	if err := flags.Parse(args); err != nil {
		return s, fmt.Errorf("%w. It goes like this:\n  %s", err, runUsage)
	}
	program := flags.Args()
	if len(program) == 0 {
		return s, fmt.Errorf("which program? Write it after --, like this:\n  %s", runUsage)
	}
	if err := errors.Join(checkName(s.name), checkURL(s.url)); err != nil {
		return s, fmt.Errorf("%w. It goes like this:\n  %s", err, runUsage)
	}
	if s.ready != "" && !strings.HasPrefix(s.ready, "/") {
		return s, fmt.Errorf("--ready is a path at the program's URL, like /readyz, and not %q", s.ready)
	}
	var err error
	if s.client, err = newClient(os.Getenv("REGISTRY_WRITE_PASSWORD")); err != nil {
		return s, err
	}
	s.cmd = exec.Command(program[0], program[1:]...)
	s.cmd.Env = withoutPasswords(os.Environ())
	// The program gets our own files, and no pipes through us: it must be able to go on writing if we're killed.
	s.cmd.Stdin, s.cmd.Stdout, s.cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return s, nil
}

// withoutPasswords: whoever can write to the registry can receive other programs' requests. The started program doesn't need that.
func withoutPasswords(env []string) []string {
	var kept []string
	for _, pair := range env {
		name, _, _ := strings.Cut(pair, "=")
		switch strings.ToUpper(name) { // on Windows, small letters mean the same variable
		case "REGISTRY_WRITE_PASSWORD", "REGISTRY_READ_PASSWORD", "REGISTRY_PEER_PASSWORD":
		default:
			kept = append(kept, pair)
		}
	}
	return kept
}

// ANCHOR: run_program

// runProgram returns the program's exit code once it has ended. The error is only for a program that never started.
func runProgram(s runSettings) (code int, err error) {
	if err := nobodyAt(s.url); err != nil {
		return 0, err
	}
	if s.signals == nil { // only now, so that Ctrl+C still ends us before there's a program
		signals := make(chan os.Signal, 8)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP) // the last one: the terminal was closed
		defer signal.Stop(signals)
		s.signals = signals
	}
	if err := s.cmd.Start(); err != nil {
		return 0, fmt.Errorf("can't start the program: %w", err)
	}
	s.log.Info("started", "pid", s.cmd.Process.Pid, "service", s.name) // whoever finds us killed needs the number
	ended := make(chan struct{})
	go func() {
		s.cmd.Wait() // the exit code is in ProcessState
		close(ended)
	}()

	k := startKeeping(s)
	for {
		select {
		case <-ended:
			k.signOff(k.lastTry)
			k.signOffLate()
			return exitCode(s.cmd.ProcessState), nil
		case sig := <-s.signals:
			wasListed := k.signOff(k.goodbye)
			if !onlyWeWereTold(sig) {
				continue // the program was told too, and ends when it's ready
			}
			if wasListed {
				select {
				case <-time.After(s.spread):
				case <-ended:
				}
			}
			s.cmd.Process.Signal(sig) // an error means that it has ended
		}
	}
}

// ANCHOR_END: run_program

// nobodyAt makes sure that no older program answers in place of ours.
func nobodyAt(url string) error {
	u, err := neturl.Parse(url)
	if err != nil {
		return err
	}
	port := u.Port()
	if port == "" {
		port = u.Scheme // net knows the ports of http and https
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(u.Hostname(), port), time.Second)
	if err != nil {
		return nil
	}
	conn.Close()
	return fmt.Errorf("something listens at %s already. Stop it first, or give this copy another port, in --url and in its own settings", url)
}

// ANCHOR: keeper

// keeper keeps one copy on the list, in a goroutine of its own. The other fields belong to that goroutine until ended is closed.
type keeper struct {
	runSettings
	id    string // new for each run: we can only ever sign off ourselves, and never the copy that replaced us
	stop  context.CancelFunc
	ended chan struct{}

	mayBeListed bool
	unanswered  time.Time // when a register last got no clear answer
	said        string    // the last trouble that we've logged
}

func startKeeping(s runSettings) *keeper {
	ctx, stop := context.WithCancel(context.Background())
	k := &keeper{runSettings: s, id: rand.Text(), stop: stop, ended: make(chan struct{})}
	go func() {
		defer close(k.ended)
		if k.waitUntilReady(ctx) {
			k.keep(ctx)
		}
	}()
	return k
}

// keep registers the copy and reports, until ctx ends. Nothing that goes wrong here may touch the program.
func (k *keeper) keep(ctx context.Context) {
	listed, heard, replaced := false, false, 0 // heard: since we've registered, at least one report was accepted
	for ctx.Err() == nil {
		began, pause := time.Now(), k.reportEvery
		var err error
		if listed {
			err = k.client.report(ctx, k.name, k.id)
			heard = heard || err == nil
		} else {
			err = k.register(ctx)
			listed, heard = err == nil, false
		}
		if errors.Is(err, errNotListed) { // we were silent for too long, or the registry was set up anew
			if listed = false; heard {
				replaced = 0
			}
			if replaced++; replaced < 3 {
				k.log.Warn("the registry doesn't know this copy any more, so it registers again", "id", k.id)
				continue
			}
			// Each time we register, somebody takes our place before we've reported once. If both of us went on like that, the list would never rest.
			err, pause = errors.New("another copy seems to use the same URL. Is --url really this machine, as others see it?"), 12*k.reportEvery
		}
		if err != nil && pause == k.reportEvery {
			pause = k.retryEvery
		}
		k.say(ctx, err)
		select {
		case <-time.After(time.Until(began.Add(pause))):
		case <-ctx.Done():
		}
	}
}

// ANCHOR_END: keeper

func (k *keeper) register(ctx context.Context) error {
	maybe, err := k.client.register(ctx, k.name, k.id, k.url)
	if maybe {
		k.unanswered = time.Now()
	}
	if err == nil {
		k.log.Info("registered", "service", k.name, "id", k.id, "url", k.url)
	}
	k.mayBeListed = k.mayBeListed || maybe || err == nil
	return err
}

// say logs trouble with the registry when it begins, changes and ends, and not each second.
func (k *keeper) say(ctx context.Context, err error) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	if ctx.Err() != nil || text == k.said {
		return
	}
	if k.said = text; err != nil {
		k.log.Warn("trouble with the registry. The program runs on, and we keep trying", "error", text)
	} else {
		k.log.Info("the registry answers again")
	}
}

func (k *keeper) waitUntilReady(ctx context.Context) bool {
	if k.ready == "" {
		return true
	}
	asker := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: noRedirects}
	for said := time.Now(); ; {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url+k.ready, nil)
		if err != nil {
			k.log.Error("can't ask whether the program is ready, so it won't be on the list. Correct --ready", "error", err.Error())
			return false
		}
		resp, err := asker.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
			err = errors.New("it answers " + resp.Status)
		}
		if time.Since(said) > 30*time.Second {
			said = time.Now()
			k.log.Warn("the program isn't ready yet, so it isn't on the list", "asked", k.url+k.ready, "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// ANCHOR: sign_off

// ANCHOR: say_goodbye

// signOff ends the keeping first: a report or a register after the sign-off would bring the copy back. It returns true if the copy
// has just gone from the list. The second time, there's nothing left to do.
func (k *keeper) signOff(limit time.Duration) bool {
	k.stop()
	<-k.ended
	if !k.mayBeListed {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	for {
		err := k.client.signOff(ctx, k.name, k.id)
		if err == nil {
			k.mayBeListed = false
			k.log.Info("signed off", "service", k.name, "id", k.id)
			return true
		}
		var no refusal
		if errors.As(err, &no) || ctx.Err() != nil {
			k.log.Warn("couldn't sign off. If the copy stays on the list, take it off with: registry forget "+k.name+" "+k.id, "error", err.Error())
			return false
		}
		time.Sleep(min(k.retryEvery, 200*time.Millisecond)) // the nodes may be choosing a leader
	}
}

// ANCHOR_END: say_goodbye

// signOffLate is for a register that never got a clear answer. A node may still be working on it, and it could arrive after our
// sign-off. Then a program that has ended would be on the list, and with one or two copies, nobody would ever remove it. So we
// wait until no node works on it any more, and sign off again.
//
// shortcut: a node that was frozen for longer than that could still pass it on. It would have to believe that it's in touch with a
// leader. Give each change a date of expiry if that's ever seen.
func (k *keeper) signOffLate() {
	if k.unanswered.IsZero() {
		return
	}
	time.Sleep(time.Until(k.unanswered.Add(k.late)))
	k.mayBeListed = true
	k.signOff(k.lastTry)
}

// ANCHOR_END: sign_off
