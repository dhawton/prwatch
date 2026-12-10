// Command prwatch serves a web page of every open PR you authored, colored by
// status: green (ready to merge), red (CI failed or conflict), yellow
// (waiting), blue (merged recently).
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed web/index.html
var page []byte

func main() {
	addr := flag.String("addr", "localhost:8787", "listen address; use your LAN IP to reach it from another device")
	window := flag.Duration("merged-window", 8*time.Hour, "how long merged PRs stay on the page")
	minInterval := flag.Duration("interval", 30*time.Second, "shortest time between GitHub polls")
	gates := flag.String("review-context", "tide,policy-bot", "comma-separated status contexts that mean approval, not CI")
	once := flag.Bool("once", false, "print the list as JSON and exit")
	tide := flag.String("tide-repos", "istio/*,solo-io/istio,solo-io/ztunnel,solo-io/proxy,solo-io/test-infra,solo-io/istio-tools,solo-io/release-builder",
		"comma-separated owner/name patterns where Prow's tide merges; a PR in tide's merge pool shows as queued")
	bots := flag.String("bots", "istio-testing", "comma-separated logins that are bots but look like people; their comments never need a reply")
	replyEvery := flag.Duration("reply-every", 5*time.Minute, "how often to check for comments that need a reply")
	ackFile := flag.String("ack-file", defaultAckFile(), "where acknowledged replies are kept; empty keeps them in memory only")
	work := flag.String("work-orgs", "", "comma-separated GitHub orgs; adds a Work button that shows only PRs in them")
	flag.Parse()

	gh := &GitHub{
		HTTP:         &http.Client{Timeout: 60 * time.Second},
		Token:        TokenSource,
		MergedWindow: *window,
		ReviewGates:  map[string]bool{},
		Bots:         map[string]bool{},
		ReplyEvery:   *replyEvery,
		AckFile:      *ackFile,
	}
	if err := gh.LoadAcks(); err != nil {
		log.Printf("acks: %v", err)
	}
	for _, t := range strings.Split(*tide, ",") {
		if t = strings.TrimSpace(t); t != "" {
			gh.TideRepos = append(gh.TideRepos, strings.ToLower(t))
		}
	}
	for _, b := range strings.Split(*bots, ",") {
		if b = strings.TrimSpace(b); b != "" {
			gh.Bots[strings.ToLower(b)] = true
		}
	}
	for _, c := range strings.Split(*gates, ",") {
		if c = strings.TrimSpace(c); c != "" {
			gh.ReviewGates[strings.ToLower(c)] = true
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *once {
		rows, rl, err := gh.Fetch(ctx)
		if err != nil {
			log.Fatal(err)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"rows": rows, "rate": rl})
		return
	}

	poller := NewPoller(gh, *minInterval)
	go poller.Run(ctx)

	var workOrgs []string
	for _, o := range strings.Split(*work, ",") {
		if o = strings.TrimSpace(o); o != "" {
			workOrgs = append(workOrgs, strings.ToLower(o))
		}
	}
	srv := &http.Server{Addr: *addr, Handler: handler(poller, workOrgs), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	fmt.Println("prwatch is up:", pageURL(*addr))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// uiVersion fingerprints the page. Every update carries it, and an open page
// with another fingerprint reloads itself, so a UI change reaches screens that
// were left open.
func uiVersion(html []byte) string {
	sum := sha256.Sum256(html)
	return hex.EncodeToString(sum[:6])
}

// event is one Server-Sent Events message.
type event struct {
	Snapshot
	UI       string   `json:"ui"`
	WorkOrgs []string `json:"work_orgs,omitempty"`
}

func handler(p *Poller, workOrgs []string) http.Handler {
	ui := uiVersion(page)
	html := bytes.ReplaceAll(page, []byte("__UI_VERSION__"), []byte(ui))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(html)
	})
	// Hides a PR's reply-needed until someone comments again.
	mux.HandleFunc("POST /api/ack/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !p.Ack(r.PathValue("id")) {
			http.Error(w, "nothing to acknowledge", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/prs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(p.Snapshot())
	})
	// Server-Sent Events: the page holds this open and gets a snapshot after
	// every poll, so it never reloads or polls us.
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		rc := http.NewResponseController(w)
		updates, stop := p.Subscribe()
		defer stop()
		ping := time.NewTicker(25 * time.Second) // keeps idle connections open
		defer ping.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case s := <-updates:
				b, err := json.Marshal(event{s, ui, workOrgs})
				if err != nil {
					return
				}
				if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
					return
				}
			case <-ping.C:
				if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
					return
				}
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	})
	return mux
}

// pageURL is the address to print for addr.
func pageURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port) + "/"
}

// defaultAckFile is $XDG_STATE_HOME/prwatch/acks.json, else ~/.local/state/prwatch/acks.json.
func defaultAckFile() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "prwatch", "acks.json")
}
