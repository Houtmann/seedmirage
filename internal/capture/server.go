package capture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"

	"seedmirage/internal/clock"
	"seedmirage/internal/emulation"
	"seedmirage/internal/trackertest"
)

// Names of the files produced in the output folder.
const (
	RawFile      = "raw.jsonl"
	ManifestFile = "manifest.json"
	ReportFile   = "report.md"
)

// Interval is the announce interval returned to the client: short, to speed up the capture.
const Interval = 60

// Config configures Run.
type Config struct {
	// Listen: listen address of the HTTP (TCP) and UDP trackers (same port).
	Listen string
	// AnnounceHost: "host:port" written into the .torrent files; default: the address actually listened on.
	AnnounceHost string
	OutDir       string
	HTTPTorrents int
	UDPTorrents  int
	Rand         *rand.Rand
	Clock        clock.Clock
	// Out receives the instructions for the user.
	Out io.Writer
	// OnListen is called, once the trackers are ready, with the listen address (HTTP and UDP).
	OnListen func(addr string)
	// References: client sources added to the deduced profile.
	References []string
}

// Run starts the trackers, writes the .torrent files and records the announces in
// raw.jsonl until ctx is canceled, then deduces the profile and writes the
// report. Nothing is overwritten: an already-used output folder is refused.
func Run(ctx context.Context, cfg Config) (*Result, error) {
	if cfg.Clock == nil || cfg.Rand == nil {
		return nil, errors.New("capture: clock and random source are required")
	}
	if err := os.MkdirAll(cfg.OutDir, 0o750); err != nil {
		return nil, fmt.Errorf("capture: %w", err)
	}
	for _, f := range []string{RawFile, ManifestFile} {
		if _, err := os.Stat(filepath.Join(cfg.OutDir, f)); err == nil {
			return nil, fmt.Errorf("capture: %s already exists in %s (use another --out, or --infer-only to re-analyze it)", f, cfg.OutDir)
		}
	}

	httpT, err := trackertest.ListenHTTP(cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("capture: HTTP listen on %s: %w", cfg.Listen, err)
	}
	defer httpT.Close()
	addr := httpT.Addr()
	udpT, err := trackertest.ListenUDP(addr)
	if err != nil {
		return nil, fmt.Errorf("capture: UDP listen on %s: %w", addr, err)
	}
	defer udpT.Close()

	host := cfg.AnnounceHost
	if host == "" {
		host = addr
	}
	torrents, err := GenerateTorrents(TorrentConfig{HTTP: cfg.HTTPTorrents, UDP: cfg.UDPTorrents, Host: host, Rand: cfg.Rand})
	if err != nil {
		return nil, err
	}
	man := Manifest{}
	for _, t := range torrents {
		if err := writeNew(filepath.Join(cfg.OutDir, t.Info.File), t.Data); err != nil {
			return nil, err
		}
		man.Torrents = append(man.Torrents, t.Info)
	}
	mb, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeNew(filepath.Join(cfg.OutDir, ManifestFile), append(mb, '\n')); err != nil {
		return nil, err
	}

	raw, err := os.OpenFile(filepath.Join(cfg.OutDir, RawFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // folder chosen by the user
	if err != nil {
		return nil, fmt.Errorf("capture: %w", err)
	}
	w := NewWriter(raw)
	httpT.Respond(func(r trackertest.Request) trackertest.Response {
		w.Write(FromHTTP(cfg.Clock.Now(), r))
		// Short interval, no peers: only the announce matters to us.
		return trackertest.Response{Body: fmt.Appendf(nil, "d8:intervali%de5:peers0:e", Interval)}
	})
	udpT.SetAnnounce(trackertest.UDPAnnounceReply{Interval: Interval})
	udpT.OnPacket(func(p trackertest.UDPPacket) { w.Write(FromUDP(cfg.Clock.Now(), p)) })

	if cfg.Out != nil {
		printSteps(cfg.Out, cfg, addr, man)
	}
	if cfg.OnListen != nil {
		cfg.OnListen(addr)
	}

	<-ctx.Done()
	httpT.Close()
	udpT.Close()
	werr := w.Err()
	if cerr := raw.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return nil, fmt.Errorf("capture: writing %s: %w", RawFile, werr)
	}
	return Analyze(cfg.OutDir, Options{References: cfg.References})
}

// Analyze re-reads raw.jsonl (and manifest.json if present) from the folder, deduces the
// profile and writes report.md and <family>-<version>.json. The derived files
// are rewritten: the analysis can be run again.
func Analyze(dir string, opts Options) (*Result, error) {
	f, err := os.Open(filepath.Join(dir, RawFile)) //nolint:gosec // folder chosen by the user
	if err != nil {
		return nil, fmt.Errorf("capture: %w", err)
	}
	defer func() { _ = f.Close() }()
	recs, err := ReadRecords(f)
	if err != nil {
		return nil, err
	}
	if mb, err := os.ReadFile(filepath.Join(dir, ManifestFile)); err == nil { //nolint:gosec // idem
		man, err := ParseManifest(mb)
		if err != nil {
			return nil, err
		}
		if opts.Private == nil {
			opts.Private = man.PrivateFunc()
		}
	}
	res, ierr := Infer(recs, opts)
	if err := writeFile(filepath.Join(dir, ReportFile), []byte(res.Markdown())); err != nil {
		return res, err
	}
	if res.Profile != nil {
		data, err := marshalProfile(res.Profile)
		if err != nil {
			return res, err
		}
		if err := writeFile(filepath.Join(dir, res.Profile.Name+".json"), data); err != nil {
			return res, err
		}
	}
	return res, ierr
}

func marshalProfile(p *emulation.Profile) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(p); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // folder chosen by the user
	if err != nil {
		return fmt.Errorf("capture: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("capture: %w", err)
	}
	return f.Close()
}

// writeFile writes atomically (temporary file then rename).
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-capture-*")
	if err != nil {
		return fmt.Errorf("capture: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("capture: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("capture: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return fmt.Errorf("capture: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("capture: %w", err)
	}
	return nil
}

func printSteps(w io.Writer, cfg Config, addr string, man Manifest) {
	_, port, _ := net.SplitHostPort(addr)
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("Capture tracker listening on %s (HTTP and UDP, same port %s).\n", addr, port)
	p("Fake torrents written to %s:\n", cfg.OutDir)
	for _, t := range man.Torrents {
		priv := ""
		if t.Private {
			priv = ", private"
		}
		p("  %s (%s%s) %s\n", t.File, t.Transport, priv, t.AnnounceURL)
	}
	p(`
To do in the real client (the torrents have no data: the client will be a "leecher"):
  1. Add all the .torrent files above, without downloading any file, and let the client announce
     (wait for at least 2 announces per torrent: the interval is %d s).
  2. Pause ONE torrent, wait 10 s, then resume it alone (distinguishes the "torrent" and
     "session" scopes of peer_id and key).
  3. Stop everything (or close the client), wait 10 s, then restart it: all the torrents
     restart together. Wait for one more announce.
  4. Remove the torrents from the client (sends "stopped").
Then Ctrl-C here: the profile and report.md are written to %s.
`, Interval, cfg.OutDir)
}
