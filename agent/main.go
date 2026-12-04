package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

type radioReport struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	FreqHz *int64 `json:"freq_hz"`
	// Band is only populated when contest_mode is enabled; it carries the
	// band name ("20M") in place of FreqHz, which is set nil in that case.
	// When contest_mode is off, Band stays nil and FreqHz is sent as normal.
	Band      *string `json:"band"`
	Mode      *string `json:"mode"`
	Operator  *string `json:"operator"`
	Connected bool    `json:"connected"`
	Source    string  `json:"source"`
	// Tx is live transmit state, and only the TCI path can ever set it:
	// TCI is a direct link to the radio and says so explicitly (trx:),
	// while N1MM/DXLog's <RadioInfo> broadcast describes where a radio is
	// tuned, not whether it's keyed. The other sources leave this false
	// rather than inferring one, so a false here always means "not
	// transmitting", never "we couldn't tell".
	Tx bool `json:"tx"`
}

type reportPayload struct {
	StationID   string        `json:"station_id"`
	StationName string        `json:"station_name"`
	Radios      []radioReport `json:"radios"`
	// LastWorked is the last QSO the logger broadcast as an ADIF record
	// (adif.go), or nil when the add-on is off or nothing has been logged
	// since the agent started. Station-level, not per radio: an ADIF
	// record says which band and mode a QSO was on, but nothing that
	// reliably ties it to one of this station's radios.
	LastWorked *lastWorked `json:"last_worked,omitempty"`
}

// smeterPayload is POST /api/smeter: each TCI radio's signal level, sent
// every smeter_interval_seconds when the feature is on (config.go
// resolveSmeter). Separate from the status report so the meter can move
// every second without the whole report doing so.
type smeterPayload struct {
	StationID string          `json:"station_id"`
	Radios    []smeterReading `json:"radios"`
}

type smeterReading struct {
	ID string `json:"id"`
	// Signal level in dBm; null when there's no fresh reading. Not masked
	// by contest_mode: a signal level says nothing about the frequency.
	SmeterDbm *int `json:"smeter_dbm"`
}

func tciSourceKey(host string, port int) string {
	return fmt.Sprintf("%s:%d", host, port)
}

// maskFreq applies contest_mode masking to one radio's frequency. With
// contest mode on and a real frequency in hand, it returns (nil, &band)
// so the outbound report carries only the band name and the exact
// frequency stays on the shack LAN. With contest mode off (or no
// frequency to mask), it returns the frequency untouched and a nil band,
// i.e. exactly today's behavior.
func maskFreq(cfg *Config, freq *int64) (outFreq *int64, band *string) {
	if !cfg.ContestMode || freq == nil {
		return freq, nil
	}
	b := freqToBand(*freq)
	return nil, &b
}

// buildSnapshot is a function value chosen once at startup based on
// cfg.Source, so the report loop itself doesn't need to branch on source
// type every tick.
type snapshotFunc func() []radioReport

func startTCISources(cfg *Config) map[string]*TCISource {
	sources := make(map[string]*TCISource)
	for _, r := range cfg.Radios {
		key := tciSourceKey(r.TCIHost, r.TCIPort)
		if _, ok := sources[key]; !ok {
			src := NewTCISource(r.TCIHost, r.TCIPort)
			sources[key] = src
			go src.Run()
		}
	}
	return sources
}

func buildTCISnapshot(cfg *Config, sources map[string]*TCISource) snapshotFunc {
	return func() []radioReport {
		return tciRadiosSnapshot(cfg, sources)
	}
}

// tciSmeterSnapshot is the S-meter feed's payload, from the same live TCI
// sources as the status report. Pure, like tciRadiosSnapshot.
func tciSmeterSnapshot(cfg *Config, sources map[string]*TCISource, now time.Time) smeterPayload {
	p := smeterPayload{StationID: cfg.StationID, Radios: []smeterReading{}}
	for _, r := range cfg.Radios {
		src := sources[tciSourceKey(r.TCIHost, r.TCIPort)]
		p.Radios = append(p.Radios, smeterReading{ID: r.ID, SmeterDbm: src.GetSmeter(r.TCIReceiver, now)})
	}
	return p
}

// postJSON sends one authenticated report and logs a failure; the caller
// just moves on to the next tick either way.
func postJSON(client *http.Client, url, token string, payload interface{}) {
	body, err := json.Marshal(payload)
	if err != nil {
		log.Printf("marshal error: %v", err)
		return
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		log.Printf("request build error: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("report to %s failed: %v", url, err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		log.Printf("report to %s rejected: HTTP %d", url, resp.StatusCode)
	}
}

// tciRadiosSnapshot is the pure mapping from live TCI source state to a
// []radioReport, split out from buildTCISnapshot so a test can drive it
// with pre-populated sources (no live WebSocket). This is also where
// contest_mode masking is applied, so the test that proves the privacy
// property can exercise the real code path, not a reimplementation.
func tciRadiosSnapshot(cfg *Config, sources map[string]*TCISource) []radioReport {
	var radios []radioReport
	for _, r := range cfg.Radios {
		key := tciSourceKey(r.TCIHost, r.TCIPort)
		src := sources[key]
		freq, mode, tx := src.GetReceiver(r.TCIReceiver)
		outFreq, band := maskFreq(cfg, freq)
		radios = append(radios, radioReport{
			ID:       r.ID,
			Label:    r.Label,
			FreqHz:   outFreq,
			Band:     band,
			Mode:     mode,
			Operator: nil, // not available from TCI
			// The socket being up isn't enough: one TCI connection
			// carries every slice, so a closed slice B shares slice A's
			// live socket. ReceiverOpen is what says this slice exists.
			Connected: src.IsConnected() && src.ReceiverOpen(r.TCIReceiver),
			Source:    "tci",
			// Deliberately not masked by contest_mode. What that mode
			// protects is the exact frequency you're running -- "this
			// radio is keyed right now" gives away nothing about where,
			// and it's the most useful thing on the page while it's true.
			Tx: tx,
		})
	}
	return radios
}

func buildN1MMSnapshot(cfg *Config) snapshotFunc {
	return buildN1MMStyleSnapshot(cfg, cfg.N1MMPort, "n1mm")
}

func buildDXLogSnapshot(cfg *Config) snapshotFunc {
	// Reuses N1MMSource -- DXLog's N1MM-compatible broadcast mode speaks
	// the same wire format. See n1mm.go's header comment for the caveat
	// on how confident that assumption is.
	return buildN1MMStyleSnapshot(cfg, cfg.DXLogPort, "dxlog")
}

func buildN1MMStyleSnapshot(cfg *Config, port int, sourceLabel string) snapshotFunc {
	src := NewN1MMSource(port, cfg.DefaultOperator, sourceLabel)
	go src.Run()

	return func() []radioReport {
		return n1mmRadiosSnapshot(cfg, src, sourceLabel)
	}
}

// n1mmRadiosSnapshot is the pure mapping from live N1MM/DXLog source state
// to a []radioReport, split out from buildN1MMStyleSnapshot so a test can
// drive it with a source populated via apply() (no live UDP socket) --
// same reasoning as tciRadiosSnapshot. contest_mode masking happens here.
func n1mmRadiosSnapshot(cfg *Config, src *N1MMSource, sourceLabel string) []radioReport {
	var radios []radioReport
	for _, r := range cfg.Radios {
		freq, mode, operator, connected := src.GetRadio(r.RadioNr)
		outFreq, band := maskFreq(cfg, freq)
		radios = append(radios, radioReport{
			ID:        r.ID,
			Label:     r.Label,
			FreqHz:    outFreq,
			Band:      band,
			Mode:      mode,
			Operator:  operator,
			Connected: connected,
			Source:    sourceLabel,
		})
	}
	return radios
}

// version is stamped at build time by CI (-ldflags "-X main.version=...",
// see .github/workflows/agent-build.yml) with the repo's VERSION file plus
// the commit, so a running agent can be matched to a release -- and to the
// server's own version, shown in the status page footer. A local
// `go build` reports "dev".
var version = "dev"

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Println("stationagent", version)
		return
	}

	disableQuickEdit()

	configPath, sourceFlag, err := parseFlags(os.Args[1:])
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}

	cfg, err := loadConfig(configPath, sourceFlag)
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	log.Printf("stationagent %s starting: station=%q source=%s server=%s (report every %.0fs)",
		version, cfg.StationID, cfg.Source, cfg.ServerURL, cfg.ReportIntervalSeconds)

	var snapshot snapshotFunc
	var tciSources map[string]*TCISource
	switch cfg.Source {
	case "tci":
		tciSources = startTCISources(cfg)
		snapshot = buildTCISnapshot(cfg, tciSources)
	case "n1mm":
		snapshot = buildN1MMSnapshot(cfg)
	case "dxlog":
		snapshot = buildDXLogSnapshot(cfg)
	}

	// The last-worked add-on runs alongside whatever source is in use --
	// its own UDP listener, its own goroutine, nothing shared with the
	// radio path. If its socket can't bind, Run() logs and retries; the
	// radios keep reporting either way.
	var adifSrc *AdifSource
	if cfg.LastWorked {
		adifSrc = NewAdifSource(cfg.AdifPort)
		go adifSrc.Run()
		log.Printf("last station worked: listening for ADIF records on UDP :%d", cfg.AdifPort)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	baseURL := strings.TrimRight(cfg.ServerURL, "/")

	// The S-meter feed: its own ticker and goroutine, so a slow server
	// can't hold up the status report (or the other way round). Its own
	// short-timeout client, since a meter reading older than its interval
	// is already worthless.
	if cfg.Smeter && tciSources != nil {
		smeterEvery := time.Duration(cfg.SmeterIntervalSeconds * float64(time.Second))
		log.Printf("smeter: posting signal levels every %v", smeterEvery)
		go func() {
			smeterClient := &http.Client{Timeout: 2 * time.Second}
			t := time.NewTicker(smeterEvery)
			defer t.Stop()
			for now := range t.C {
				postJSON(smeterClient, baseURL+"/api/smeter", cfg.APIToken, tciSmeterSnapshot(cfg, tciSources, now))
			}
		}()
	}

	interval := time.Duration(cfg.ReportIntervalSeconds * float64(time.Second))
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for range ticker.C {
		payload := reportPayload{
			StationID:   cfg.StationID,
			StationName: cfg.StationName,
			Radios:      snapshot(),
		}
		if adifSrc != nil {
			payload.LastWorked = adifSrc.GetLastWorked()
		}
		postJSON(client, baseURL+"/api/report", cfg.APIToken, payload)
	}
}
