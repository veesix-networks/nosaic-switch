// SPDX-License-Identifier: Apache-2.0

package appenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The supervisor is one process that owns every execution unit: it
// starts at boot the units whose requested state is active, restarts a
// unit that exits while it is still wanted, and carries out what the
// CLI asks over ControlSocket. Each unit's lxc-execute is its child, so
// a unit's exit is the supervisor's wait returning, not something it
// has to go looking for.

// Status is one unit as the supervisor sees it. State is TR-157's
// execution unit status (Idle, Starting, Active, Stopping) plus
// Backoff: wanted, not running, waiting out a restart delay.
type Status struct {
	Name      string   `json:"name"`
	Version   string   `json:"version"`
	Requested string   `json:"requested"`
	State     string   `json:"state"`
	MemoryNow int64    `json:"memory_now"`
	Memory    string   `json:"memory"`
	Tasks     int      `json:"tasks"`
	Restarts  int      `json:"restarts"`
	LastExit  string   `json:"last_exit"`
	Since     string   `json:"since"`
	Network   string   `json:"network"`
	Sockets   []string `json:"sockets"`
	Storage   string   `json:"storage"`
	Rollback  bool     `json:"rollback"`
}

// Request is what the CLI asks; Reply is the answer.
type Request struct {
	Op   string `json:"op"`
	Name string `json:"name"`
	ID   string `json:"id"`
}

type Reply struct {
	Err   string   `json:"err"`
	Note  string   `json:"note"`
	Units []Status `json:"units"`
}

const (
	// settle is how long a unit must stay up after its first task
	// appears before a start is reported as one. A command that is
	// missing or exits at once is up for milliseconds; without this
	// `app start` and an update would call that a success.
	settle = 2 * time.Second
	// A unit that exits within shortRun of starting is failing, and
	// is restarted after a delay that doubles from backoffMin to
	// backoffMax. The delay protects the switch from an application
	// that dies in a loop; a unit that ran longer restarts at once.
	shortRun   = 10 * time.Second
	backoffMin = time.Second
	backoffMax = time.Minute
	stopGrace  = "10"
)

type unit struct {
	name string
	wake chan struct{}
	gone chan struct{}

	mu       sync.Mutex
	wanted   bool
	quit     bool
	state    string
	since    time.Time
	restarts int
	lastExit string
	started  []chan error
	idle     []chan struct{}
}

func (u *unit) poke() {
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

func (u *unit) setState(s string) {
	u.state, u.since = s, time.Now()
	if s == "Idle" {
		for _, c := range u.idle {
			close(c)
		}
		u.idle = nil
	}
}

// report answers everyone waiting on a start attempt.
func (u *unit) report(err error) {
	u.mu.Lock()
	for _, c := range u.started {
		c <- err
	}
	u.started = nil
	u.mu.Unlock()
}

func (u *unit) run() {
	defer close(u.gone)
	var backoff time.Duration
	for {
		u.mu.Lock()
		for !u.wanted && !u.quit {
			u.setState("Idle")
			u.mu.Unlock()
			<-u.wake
			u.mu.Lock()
		}
		if u.quit {
			u.setState("Idle")
			u.mu.Unlock()
			return
		}
		u.setState("Starting")
		u.mu.Unlock()

		began := time.Now()
		why := u.once()
		ran := time.Since(began)

		u.mu.Lock()
		if why != "" {
			u.lastExit = why
		}
		if !u.wanted || u.quit {
			backoff = 0
			u.mu.Unlock()
			continue
		}
		u.restarts++
		if ran < shortRun {
			backoff = min(max(backoff*2, backoffMin), backoffMax)
			u.setState("Backoff")
		} else {
			backoff = 0
		}
		u.mu.Unlock()
		if backoff > 0 {
			select {
			case <-time.After(backoff):
			case <-u.wake:
			}
		}
	}
}

// once runs the unit until its container exits, and says why it did.
func (u *unit) once() string {
	fail := func(err error) string {
		u.report(err)
		return err.Error()
	}
	m, err := load(u.name)
	if err != nil {
		return fail(err)
	}
	// Said here, by name, rather than left to the hook's failure
	// inside the runtime's log.
	if vrf := vrfOf(m.Grants.Network); vrf != "" {
		if _, err := vrfIndex(vrf); err != nil {
			return fail(err)
		}
	}
	data, err := mountData(m)
	if err != nil {
		return fail(err)
	}
	defer unmountData(u.name)
	cmd, err := command(m, data)
	if err != nil {
		return fail(err)
	}
	log, err := openLog(filepath.Join(dir(u.name), "log"))
	if err != nil {
		return fail(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return fail(fmt.Errorf("the runtime did not start: %w", err))
	}
	exited := make(chan error, 1)
	done := make(chan struct{})
	go func() { err := cmd.Wait(); close(done); exited <- err }()

	describe := func(err error) string {
		why := "exited"
		if err != nil {
			why = err.Error()
		}
		if l := lastLine(u.name); l != "" {
			why += ": " + l
		}
		return why
	}

	// Up is the unit's cgroup holding a task and still holding one
	// after settle; an exit before that is a start that failed.
	up := time.NewTimer(time.Hour)
	up.Stop()
	seen := false
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	stopping := false
	// lxc-stop asks, waits stopGrace seconds and then kills; the exit
	// arrives on exited either way. A container still being set up
	// refuses the stop, so it is asked again until the exit is seen.
	halt := func() {
		for {
			if exec.Command("lxc-stop", "-n", u.name, "-P", RunDir, "-t", stopGrace).Run() == nil {
				return
			}
			select {
			case <-done:
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	remade := watchSockets(m.Grants.Sockets, done)
	stale := ""
	for {
		select {
		case err := <-exited:
			if stale != "" {
				return "started again: " + stale + " was made again by its server"
			}
			why := describe(err)
			u.report(fmt.Errorf("it did not stay up: %s", why))
			return why
		case path := <-remade:
			// The container holds the socket that was there when it
			// started (sockwatch.go). It is ended here and run() starts
			// it again, with the socket that is there now.
			u.mu.Lock()
			restart := !stopping
			stopping = true
			u.mu.Unlock()
			if restart {
				stale = path
				go halt()
			}
		case <-tick.C:
			if !seen && populated(u.name) {
				seen = true
				up.Reset(settle)
			}
		case <-up.C:
			tick.Stop()
			u.mu.Lock()
			if !stopping {
				u.setState("Active")
			}
			u.mu.Unlock()
			u.report(nil)
		case <-u.wake:
			u.mu.Lock()
			stop := (!u.wanted || u.quit) && !stopping
			if stop {
				stopping = true
				u.setState("Stopping")
			}
			u.mu.Unlock()
			if stop {
				go halt()
			}
		}
	}
}

func populated(name string) bool {
	b, err := os.ReadFile(filepath.Join(cgroupRoot, pool, name, "cgroup.events"))
	return err == nil && strings.Contains(string(b), "populated 1")
}

// Supervisor owns the units of one switch.
type Supervisor struct {
	// ops serialises lifecycle operations: an update and a stop of the
	// same unit must not interleave.
	ops sync.Mutex

	mu    sync.Mutex
	units map[string]*unit
	env   *Environment
}

func (s *Supervisor) unit(name string) *unit {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.units[name]; ok {
		return u
	}
	u := &unit{name: name, wake: make(chan struct{}, 1), gone: make(chan struct{}), state: "Idle", since: time.Now()}
	s.units[name] = u
	go u.run()
	return u
}

func (s *Supervisor) usable() error {
	if len(s.env.Missing) > 0 {
		return fmt.Errorf("this switch cannot host applications: it lacks %s", strings.Join(s.env.Missing, ", "))
	}
	return nil
}

// up makes a unit wanted and waits for the attempt's result.
func (s *Supervisor) up(name string) error {
	if err := s.usable(); err != nil {
		return err
	}
	if _, err := load(name); err != nil {
		return err
	}
	u := s.unit(name)
	u.mu.Lock()
	if u.wanted && u.state == "Active" {
		u.mu.Unlock()
		return nil
	}
	c := make(chan error, 1)
	u.started = append(u.started, c)
	u.wanted = true
	u.mu.Unlock()
	u.poke()
	select {
	case err := <-c:
		return err
	case <-time.After(2 * time.Minute):
		return errors.New("no answer from the runtime in two minutes")
	}
}

// down makes a unit unwanted and waits for it to be idle.
func (s *Supervisor) down(name string) {
	s.mu.Lock()
	u, ok := s.units[name]
	s.mu.Unlock()
	if !ok {
		return
	}
	c := make(chan struct{})
	u.mu.Lock()
	u.wanted = false
	if u.state == "Idle" {
		u.mu.Unlock()
		return
	}
	u.idle = append(u.idle, c)
	u.mu.Unlock()
	u.poke()
	<-c
}

func (s *Supervisor) start(name string) error {
	if err := setRequestedIfInstalled(name, "active"); err != nil {
		return err
	}
	if err := s.up(name); err != nil {
		return fmt.Errorf("%s did not start: %w (it stays requested, and is tried again)", name, err)
	}
	return nil
}

func setRequestedIfInstalled(name, state string) error {
	if _, err := load(name); err != nil {
		return err
	}
	return setRequested(name, state)
}

func (s *Supervisor) stop(name string) error {
	if err := setRequestedIfInstalled(name, "idle"); err != nil {
		return err
	}
	s.down(name)
	return nil
}

// swap makes version id current, keeping what was current as previous,
// and brings the unit back if it was wanted. A version that does not
// start is undone: the old one is current again and running, and the
// error says so.
func (s *Supervisor) swap(name, id string, drop bool) (string, error) {
	old := pointsAt(name, "current")
	if id == "" || id == old {
		return "", fmt.Errorf("%s has no other version to switch to", name)
	}
	if _, err := os.Stat(filepath.Join(dir(name), "versions", id, "manifest.json")); err != nil {
		return "", fmt.Errorf("%s has no version %s", name, id)
	}
	var next Manifest
	if err := readJSON(filepath.Join(dir(name), "versions", id, "manifest.json"), &next); err != nil {
		return "", err
	}
	if fi, err := os.Stat(filepath.Join(dir(name), "data.img")); err == nil && next.Limits.Storage != "" {
		if want, _ := parseSize("limits.storage", next.Limits.Storage); want != fi.Size() {
			return "", fmt.Errorf("%s keeps %dM of storage and the new version asks for %s: storage is not resized",
				name, fi.Size()>>20, next.Limits.Storage)
		}
	}
	wanted := Requested(name) == "active"
	oldPrevious := pointsAt(name, "previous")
	s.down(name)
	if err := point(name, "current", id); err != nil {
		return "", err
	}
	point(name, "previous", old)
	if wanted {
		if err := s.up(name); err != nil {
			s.down(name)
			point(name, "current", old)
			if oldPrevious != "" && oldPrevious != id {
				point(name, "previous", oldPrevious)
			} else {
				os.Remove(version(name, "previous"))
			}
			if drop {
				os.RemoveAll(filepath.Join(dir(name), "versions", id))
			}
			back := s.up(name)
			msg := fmt.Sprintf("version %s did not start (%v); %s is back on version %s", next.Version, err, name, versionOf(name))
			if back != nil {
				msg += fmt.Sprintf(", which did not start either: %v", back)
			}
			return "", errors.New(msg)
		}
	}
	prune(name)
	return fmt.Sprintf("%s is on version %s", name, next.Version), nil
}

func versionOf(name string) string {
	m, err := load(name)
	if err != nil {
		return "?"
	}
	return m.Version
}

func (s *Supervisor) uninstall(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("name %q", name)
	}
	if _, err := load(name); err == nil {
		setRequested(name, "idle")
	}
	s.mu.Lock()
	u, ok := s.units[name]
	s.mu.Unlock()
	if ok {
		s.down(name)
		u.mu.Lock()
		u.quit = true
		u.mu.Unlock()
		u.poke()
		<-u.gone
		s.mu.Lock()
		delete(s.units, name)
		s.mu.Unlock()
	}
	unmountData(name)
	os.RemoveAll(filepath.Join(RunDir, name))
	os.Remove(filepath.Join(cgroupRoot, pool, name))
	os.Remove(filepath.Join(cgroupRoot, pool+".monitor", name))
	return remove(name)
}

func (s *Supervisor) status() []Status {
	var out []Status
	for _, name := range Names() {
		m, err := load(name)
		if err != nil {
			continue
		}
		st := Status{Name: name, Version: m.Version, Requested: Requested(name), State: "Idle",
			Memory: m.Limits.Memory, Network: m.Grants.Network, Sockets: m.Grants.Sockets,
			Storage: m.Limits.Storage, Rollback: pointsAt(name, "previous") != ""}
		s.mu.Lock()
		u := s.units[name]
		s.mu.Unlock()
		if u != nil {
			u.mu.Lock()
			st.State, st.Restarts, st.LastExit = u.state, u.restarts, u.lastExit
			st.Since = u.since.UTC().Format(time.RFC3339)
			u.mu.Unlock()
		}
		if st.State == "Active" || st.State == "Starting" {
			cg := filepath.Join(cgroupRoot, pool, name)
			st.MemoryNow = readInt(filepath.Join(cg, "memory.current"))
			st.Tasks = int(readInt(filepath.Join(cg, "pids.current")))
		}
		out = append(out, st)
	}
	return out
}

func (s *Supervisor) handle(r Request) Reply {
	if r.Op == "status" {
		return Reply{Units: s.status()}
	}
	s.ops.Lock()
	defer s.ops.Unlock()
	var err error
	var note string
	switch r.Op {
	case "start":
		err = s.start(r.Name)
	case "stop":
		err = s.stop(r.Name)
	case "update":
		if err = s.usable(); err == nil {
			note, err = s.swap(r.Name, r.ID, true)
		}
	case "rollback":
		if err = s.usable(); err == nil {
			note, err = s.swap(r.Name, pointsAt(r.Name, "previous"), false)
		}
	case "uninstall":
		err = s.uninstall(r.Name)
	case "pool":
		s.env, err = Prepare()
	default:
		err = fmt.Errorf("unknown request %q", r.Op)
	}
	if err != nil {
		// A version staged for an update that was refused is not
		// left behind.
		if r.Op == "update" && pointsAt(r.Name, "current") != "" {
			prune(r.Name)
		}
		return Reply{Err: err.Error()}
	}
	return Reply{Note: note}
}

// Supervise runs until ctx ends, then stops every unit without
// changing what was requested of it, so the next boot starts the same
// ones.
func Supervise(ctx context.Context, logf func(string, ...any)) error {
	env, err := Prepare()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(RunDir, 0o700); err != nil {
		return err
	}
	s := &Supervisor{units: map[string]*unit{}, env: env}
	if len(env.Missing) > 0 {
		logf("this switch cannot host applications: it lacks %s", strings.Join(env.Missing, ", "))
	}

	os.Remove(ControlSocket)
	ln, err := net.Listen("unix", ControlSocket)
	if err != nil {
		return err
	}
	os.Chmod(ControlSocket, 0o600)
	defer os.Remove(ControlSocket)

	for _, name := range Names() {
		prune(name)
		if Requested(name) != "active" || len(env.Missing) > 0 {
			continue
		}
		go func() {
			if err := s.up(name); err != nil {
				logf("%s did not start: %v", name, err)
			} else {
				logf("%s started", name)
			}
		}()
	}

	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			break
		}
		go func() {
			defer conn.Close()
			var r Request
			if json.NewDecoder(conn).Decode(&r) != nil {
				return
			}
			json.NewEncoder(conn).Encode(s.handle(r))
		}()
	}

	s.ops.Lock()
	var wg sync.WaitGroup
	for _, name := range Names() {
		wg.Add(1)
		go func() { defer wg.Done(); s.down(name) }()
	}
	wg.Wait()
	return nil
}

// Call asks the supervisor one thing.
func Call(r Request) (*Reply, error) {
	conn, err := net.DialTimeout("unix", ControlSocket, 2*time.Second)
	if err != nil {
		return nil, errors.New("the apps service is not running on this switch")
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(r); err != nil {
		return nil, err
	}
	var reply Reply
	if err := json.NewDecoder(conn).Decode(&reply); err != nil {
		return nil, fmt.Errorf("the apps service gave no answer: %w", err)
	}
	if reply.Err != "" {
		return nil, errors.New(reply.Err)
	}
	return &reply, nil
}
