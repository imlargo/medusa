package admin

import (
	"fmt"
	"io"
	"net/http"
	"runtime/pprof"
	"runtime/trace"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The profiler is written on runtime/pprof and not taken from
// net/http/pprof: importing that package registers its handlers on
// http.DefaultServeMux, in every program that links this one, whether or
// not it asked for a profiler.

const (
	// defaultProfile is how long a CPU profile or a trace runs when the
	// request does not say.
	defaultProfile = 30 * time.Second
	// maxProfile bounds what one request can ask for.
	maxProfile = 5 * time.Minute
)

func registerPprof(mux *http.ServeMux) {
	mux.HandleFunc("GET /debug/pprof/{$}", profileIndex)
	mux.HandleFunc("GET /debug/pprof/profile", cpuProfile)
	mux.HandleFunc("GET /debug/pprof/trace", executionTrace)
	mux.HandleFunc("GET /debug/pprof/{name}", namedProfile)
}

// profileIndex lists the profiles, one per line with how many samples
// each has, as plain text.
func profileIndex(w http.ResponseWriter, _ *http.Request) {
	profiles := pprof.Profiles()
	slices.SortFunc(profiles, func(a, b *pprof.Profile) int { return strings.Compare(a.Name(), b.Name()) })

	var list strings.Builder
	for _, profile := range profiles {
		fmt.Fprintf(&list, "%s\t%d\n", profile.Name(), profile.Count())
	}
	list.WriteString("profile\tCPU, for ?seconds=30\ntrace\texecution trace, for ?seconds=30\n")

	plain(w)
	// The client went away: nothing to do about it.
	_, _ = io.WriteString(w, list.String())
}

// namedProfile serves one of the runtime's profiles: heap, goroutine,
// allocs, block, mutex, threadcreate. With ?debug=1 or 2 it is text.
func namedProfile(w http.ResponseWriter, r *http.Request) {
	profile := pprof.Lookup(r.PathValue("name"))
	if profile == nil {
		http.Error(w, "no such profile", http.StatusNotFound)
		return
	}
	if r.URL.Query().Has("seconds") {
		// What it would mean is the change of the profile over that time.
		// Answering with the whole profile would pass for it.
		http.Error(w, "seconds is for profile and trace: this profile is the total since the process started", http.StatusBadRequest)
		return
	}
	debug, _ := strconv.Atoi(r.URL.Query().Get("debug"))
	if debug != 0 {
		plain(w)
	} else {
		binary(w, profile.Name())
	}
	// The client went away, or the profile is cut short: nothing to add.
	_ = profile.WriteTo(w, debug)
}

func cpuProfile(w http.ResponseWriter, r *http.Request) {
	run, ok := profileFor(w, r)
	if !ok {
		return
	}
	binary(w, "profile")
	if err := pprof.StartCPUProfile(w); err != nil {
		// One at a time, in the whole process.
		refuse(w, "a CPU profile is already running")
		return
	}
	wait(r, run)
	pprof.StopCPUProfile()
}

func executionTrace(w http.ResponseWriter, r *http.Request) {
	run, ok := profileFor(w, r)
	if !ok {
		return
	}
	binary(w, "trace")
	if err := trace.Start(w); err != nil {
		refuse(w, "a trace is already running")
		return
	}
	wait(r, run)
	trace.Stop()
}

// profileFor reads how long the profile runs, and moves the deadline the
// server has for writing the response past it: the server's own is for
// answers that take a moment.
func profileFor(w http.ResponseWriter, r *http.Request) (time.Duration, bool) {
	run := defaultProfile
	if raw := r.URL.Query().Get("seconds"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds < 1 || seconds > int(maxProfile.Seconds()) {
			http.Error(w, "seconds is a number from 1 to "+strconv.Itoa(int(maxProfile.Seconds())), http.StatusBadRequest)
			return 0, false
		}
		run = time.Duration(seconds) * time.Second
	}
	// A writer that has no deadline to move keeps the server's.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(run + 10*time.Second))
	return run, true
}

// wait lasts d, or until the client goes away or the server stops.
func wait(r *http.Request, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.Context().Done():
	}
}

func plain(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func binary(w http.ResponseWriter, name string) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func refuse(w http.ResponseWriter, message string) {
	w.Header().Del("Content-Disposition")
	plain(w)
	http.Error(w, message, http.StatusConflict)
}
