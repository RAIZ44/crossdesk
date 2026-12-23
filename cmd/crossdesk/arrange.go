package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

//go:embed arrange.html
var arrangePage []byte

// arrangeIdle ends the page's server after the page is gone. Browsers slow a
// hidden tab's timers down to once a minute, so allow for a few misses.
const arrangeIdle = 5 * time.Minute

// arrangeServer serves the arrange page to this computer only. Any local
// program could connect, and any website could try to, so every request that
// reads or changes something needs the token from the page's address.
type arrangeServer struct {
	dir    string
	token  string
	host   string
	quit   context.CancelFunc
	mine   func() (screenInfo, error) // this computer's screens, read directly
	lastMS atomic.Int64
	saving sync.Mutex
}

type arrangeState struct {
	screensFile
	Layout  *layoutFile `json:"layout"`
	Running bool        `json:"running"`
}

func runArrange() error {
	dir, err := configDir()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	s := &arrangeServer{dir: dir, token: rand.Text(), host: ln.Addr().String(), quit: cancel, mine: sync.OnceValues(myScreens)}
	s.lastMS.Store(time.Now().UnixMilli())
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)

	// The token follows #, so browsers keep it out of requests and referrers.
	url := "http://" + s.host + "/#" + s.token
	fmt.Println("Arrange your screens in the browser. If it did not open, go to")
	fmt.Println("  " + url)
	if err := openBrowser(url); err != nil {
		fmt.Fprintln(os.Stderr, "crossdesk: could not open the browser:", err)
	}

	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			stop, done := context.WithTimeout(context.Background(), time.Second)
			defer done()
			_ = srv.Shutdown(stop)
			return nil
		case <-tick.C:
			if time.Since(time.UnixMilli(s.lastMS.Load())) > arrangeIdle {
				cancel()
			}
		}
	}
}

func openBrowser(url string) error {
	if runtime.GOOS == "windows" {
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Run()
	}
	return exec.Command("open", url).Run()
}

func (s *arrangeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// Reject other names for this address (DNS rebinding).
	if r.Host != s.host {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/" {
		h.Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(arrangePage)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Crossdesk-Token")), []byte(s.token)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	s.lastMS.Store(time.Now().UnixMilli())
	switch r.Method + " " + r.URL.Path {
	case "GET /state":
		s.reply(w)
	case "POST /layout":
		var f layoutFile
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&f); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		f.Rev = 1 // editLayout picks the real one
		l, err := f.layout()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.saving.Lock()
		_, err = editLayout(s.dir, l)
		s.saving.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.reply(w)
	case "POST /done":
		w.WriteHeader(http.StatusNoContent)
		s.quit()
	default:
		http.NotFound(w, r)
	}
}

func (s *arrangeServer) reply(w http.ResponseWriter) {
	st, err := s.state()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(st)
}

// myScreens must not be used while Crossdesk runs: on Windows a second
// platform.New restores the cursor that the running one may be hiding.
func myScreens() (screenInfo, error) {
	p, err := platform.New()
	if err != nil {
		return screenInfo{}, err
	}
	defer p.Close()
	me := screenInfo{OS: p.OS()}
	me.Name, _ = os.Hostname()
	me.Displays, err = p.Displays()
	return me, err
}

func (s *arrangeServer) state() (arrangeState, error) {
	var st arrangeState
	path := filepath.Join(s.dir, screensName)
	if err := readJSON(path, &st.screensFile); err != nil {
		st.screensFile = screensFile{} // missing or damaged: Crossdesk rewrites it
	}
	if info, err := os.Stat(path); err == nil {
		st.Running = !st.Stopped && time.Since(info.ModTime()) < aliveLimit
	}
	if l, _ := loadLayout(s.dir); l != nil {
		f := toLayoutFile(*l)
		st.Layout = &f
	} else if st.Running {
		st.Layout = st.screensFile.Layout
	}
	if !st.Running {
		me, err := s.mine()
		if err != nil {
			return st, err
		}
		st.Me = me
		st.Connected, st.Pinned = false, false
		// What the next start will use.
		side, err := peerPosition("", false)
		if err != nil {
			side = proto.SideNone
		}
		st.Side = side.String()
	}
	if len(st.Me.Displays) == 0 {
		return st, errors.New("this computer's screens could not be read")
	}
	return st, nil
}
