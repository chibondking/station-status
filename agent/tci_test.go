package main

import (
	"testing"
	"time"
)

func TestParseAndApply(t *testing.T) {
	frame := "vfo:0,0,14080500;modulation:0,USB;vfo:1,0,7074000;modulation:1,USB;"
	pairs := parseTCIMessage(frame)
	if len(pairs) != 4 {
		t.Fatalf("expected 4 commands, got %d: %v", len(pairs), pairs)
	}

	src := NewTCISource("127.0.0.1", 40001)
	for _, p := range pairs {
		src.apply(p[0].(string), p[1].([]string))
	}

	freq0, mode0, _ := src.GetReceiver(0)
	if freq0 == nil || *freq0 != 14080500 {
		t.Fatalf("receiver 0 freq: got %v, want 14080500", freq0)
	}
	if mode0 == nil || *mode0 != "USB" {
		t.Fatalf("receiver 0 mode: got %v, want USB", mode0)
	}

	freq1, mode1, _ := src.GetReceiver(1)
	if freq1 == nil || *freq1 != 7074000 {
		t.Fatalf("receiver 1 freq: got %v, want 7074000", freq1)
	}
	if mode1 == nil || *mode1 != "USB" {
		t.Fatalf("receiver 1 mode: got %v, want USB", mode1)
	}
}

// TestRealAetherSDRCapture uses lines copy-pasted from an actual AetherSDR
// TCI session (websocat capture), including the stray-comma artifact that
// showed up joining two messages. This is a regression test against real
// hardware output, not just the documented spec.
func TestRealAetherSDRCapture(t *testing.T) {
	lines := []string{
		"rx_smeter:0,-91;",
		"vfo:1,0,1840000;",
		"dds:1,3865000;",
		"vfo:1,0,1840000;",
		"dds:1,1840000;",
		"vfo:1,0,1854500;",
		"dds:1,1840000;",
		"vfo:0,0,3689250;",
		"dds:0,3694284;",
		"active_slice:0,A;",
		"vfo:0,0,3688700;",
		"dds:0,3694284;",
		"modulation:0,usb;",
		"rx_filter_band:0,100,2200;",
		"rx_smeter:0,-92;",
		"rx_filter_band:0,100,2800;",
		"rx_smeter:0,-91;",
		// the actual artifact seen in the real capture: two messages
		// joined by a stray comma instead of a clean ';' boundary
		"rx_smeter:0,-91;,modulation:0,cw;",
		"rx_smeter:0,-91;",
		"sql_enable:0,true;",
		"rx_filter_band:0,-200,200;",
	}

	src := NewTCISource("127.0.0.1", 40001)
	for _, line := range lines {
		for _, p := range parseTCIMessage(line) {
			src.apply(p[0].(string), p[1].([]string))
		}
	}

	freq0, mode0, _ := src.GetReceiver(0)
	if freq0 == nil || *freq0 != 3688700 {
		t.Fatalf("receiver 0 freq: got %v, want 3688700", freq0)
	}
	// The real capture ends with modulation:0,cw -- despite arriving via
	// the comma-joined artifact line. If this fails, the comma-stripping
	// fix regressed.
	if mode0 == nil || *mode0 != "CW" {
		t.Fatalf("receiver 0 mode: got %v, want CW (normalized uppercase from 'cw')", mode0)
	}

	freq1, _, _ := src.GetReceiver(1)
	if freq1 == nil || *freq1 != 1854500 {
		t.Fatalf("receiver 1 freq: got %v, want 1854500", freq1)
	}
}

func TestMalformedFrameDoesNotPanic(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	for _, p := range parseTCIMessage("vfo:garbage;modulation:0;garbage_no_colon;;") {
		src.apply(p[0].(string), p[1].([]string))
	}
	// just must not panic
}

// --- Transmit state (trx:) ------------------------------------------------
//
// These cover the per-receiver TX tracking behind the page's [TX] chip.
// Note that unlike the capture test above, the trx: command name itself
// has not been verified against real AetherSDR output -- see tci.go's
// header. What these prove is that IF the stream says trx:, we track it
// per receiver, we don't get stuck on, and we don't guess.

func TestTrxPerReceiver(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	// Both slices tuned up, then only slice 1 keys.
	for _, line := range []string{
		"vfo:0,0,14074000;",
		"vfo:1,0,7074000;",
		"trx:1,true;",
	} {
		for _, p := range parseTCIMessage(line) {
			src.apply(p[0].(string), p[1].([]string))
		}
	}

	if _, _, tx0 := src.GetReceiver(0); tx0 {
		t.Fatal("receiver 0 must not read as transmitting: only receiver 1 was keyed")
	}
	if _, _, tx1 := src.GetReceiver(1); !tx1 {
		t.Fatal("receiver 1 must read as transmitting after trx:1,true")
	}

	// Unkey.
	for _, p := range parseTCIMessage("trx:1,false;") {
		src.apply(p[0].(string), p[1].([]string))
	}
	if _, _, tx1 := src.GetReceiver(1); tx1 {
		t.Fatal("receiver 1 must stop reading as transmitting after trx:1,false")
	}
}

// The optional third field says what keyed the radio ("mic", "vox",
// "tci"). It must not change whether we read it as transmitting.
func TestTrxIgnoresSignalSource(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	for _, p := range parseTCIMessage("trx:0,true,mic;") {
		src.apply(p[0].(string), p[1].([]string))
	}
	if _, _, tx := src.GetReceiver(0); !tx {
		t.Fatal("trx:0,true,mic must read as transmitting")
	}
}

// A value we can't parse leaves the previous state alone rather than
// defaulting to false: dropping the chip mid-transmission is the one
// direction that actively misleads an operator reading the page.
func TestTrxUnparseableKeepsPreviousState(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	for _, line := range []string{"trx:0,true;", "trx:0,maybe;", "trx:0;"} {
		for _, p := range parseTCIMessage(line) {
			src.apply(p[0].(string), p[1].([]string))
		}
	}
	if _, _, tx := src.GetReceiver(0); !tx {
		t.Fatal("garbage trx: value must not clear a known-true transmit state")
	}
}

// The stuck-chip guard: TCI only ever tells us TX ended by sending
// trx:<rx>,false, so losing the socket mid-transmission has to clear it
// here or the page shows a radio keyed forever.
func TestDisconnectClearsTransmitState(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	for _, p := range parseTCIMessage("vfo:0,0,14074000;trx:0,true;") {
		src.apply(p[0].(string), p[1].([]string))
	}
	src.setConnected(true)
	if _, _, tx := src.GetReceiver(0); !tx {
		t.Fatal("precondition: receiver 0 should be transmitting")
	}

	src.setConnected(false)

	freq, _, tx := src.GetReceiver(0)
	if tx {
		t.Fatal("transmit state must be cleared when the TCI connection drops")
	}
	// Frequency is deliberately NOT cleared -- it's still the last place
	// that radio was, and the server blanks it once the radio reads offline.
	if freq == nil || *freq != 14074000 {
		t.Fatalf("frequency must survive a disconnect, got %v", freq)
	}
}

// --- S-meter (rx_smeter:) ---------------------------------------------------

func applyLines(src *TCISource, lines ...string) {
	for _, line := range lines {
		for _, p := range parseTCIMessage(line) {
			src.apply(p[0].(string), p[1].([]string))
		}
	}
}

func TestSmeterRealCaptureForm(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	// AetherSDR's receiver,dbm -- including the comma-joined artifact
	applyLines(src, "rx_smeter:0,-92;", "rx_smeter:0,-91;,modulation:0,cw;", "rx_smeter:1,-120;")
	now := time.Now()
	if v := src.GetSmeter(0, now); v == nil || *v != -91 {
		t.Fatalf("receiver 0 smeter: got %v, want -91", v)
	}
	if v := src.GetSmeter(1, now); v == nil || *v != -120 {
		t.Fatalf("receiver 1 smeter: got %v, want -120", v)
	}
	if v := src.GetSmeter(2, now); v != nil {
		t.Fatalf("receiver 2 never sent a reading, got %v", *v)
	}
}

func TestSmeterSpecFormAndDecimals(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	applyLines(src, "rx_smeter:0,0,-73.6;") // receiver,vfo,dbm
	if v := src.GetSmeter(0, time.Now()); v == nil || *v != -74 {
		t.Fatalf("got %v, want -74 (last field, rounded)", v)
	}
}

func TestSmeterIgnoresGarbageAndKeepsLastGood(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	applyLines(src, "rx_smeter:0,-80;", "rx_smeter:0,loud;", "rx_smeter:0,-999;", "rx_smeter:0;", "rx_smeter:x,-50;")
	if v := src.GetSmeter(0, time.Now()); v == nil || *v != -80 {
		t.Fatalf("got %v, want the last good reading -80", v)
	}
}

func TestSmeterGoesStaleAndClearsOnDisconnect(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	applyLines(src, "rx_smeter:0,-80;")
	if v := src.GetSmeter(0, time.Now().Add(smeterFreshFor+time.Second)); v != nil {
		t.Fatalf("a reading older than smeterFreshFor must not be reported, got %d", *v)
	}
	src.setConnected(true)
	src.setConnected(false)
	if v := src.GetSmeter(0, time.Now()); v != nil {
		t.Fatalf("a dropped connection must clear the reading, got %d", *v)
	}
}

func TestSmeterSnapshotPerRadio(t *testing.T) {
	cfg := &Config{StationID: "s1", Radios: []RadioConfig{
		{ID: "a", TCIHost: "127.0.0.1", TCIPort: 40001, TCIReceiver: 0},
		{ID: "b", TCIHost: "127.0.0.1", TCIPort: 40001, TCIReceiver: 1},
	}}
	src := NewTCISource("127.0.0.1", 40001)
	applyLines(src, "rx_smeter:0,-85;")
	p := tciSmeterSnapshot(cfg, map[string]*TCISource{tciSourceKey("127.0.0.1", 40001): src}, time.Now())
	if p.StationID != "s1" || len(p.Radios) != 2 {
		t.Fatalf("unexpected payload %+v", p)
	}
	if p.Radios[0].ID != "a" || p.Radios[0].SmeterDbm == nil || *p.Radios[0].SmeterDbm != -85 {
		t.Fatalf("radio a: got %+v", p.Radios[0])
	}
	if p.Radios[1].SmeterDbm != nil {
		t.Fatalf("radio b has no reading, got %d", *p.Radios[1].SmeterDbm)
	}
}

// --- rx_enable: (slice open/close) -----------------------------------------

// What AetherSDR sends when slice B is closed while A stays up: the socket
// stays connected, so only rx_enable:1,false says B is gone.
func TestRxEnableFalseClosesThatReceiverOnly(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	src.setConnected(true)
	applyLines(src,
		"vfo:0,0,14025000;modulation:0,cw;rx_enable:0,true;",
		"vfo:1,0,7030000;modulation:1,cw;rx_enable:1,true;",
		"trx:1,true;rx_smeter:1,-80;",
	)
	if !src.ReceiverOpen(0) || !src.ReceiverOpen(1) {
		t.Fatal("precondition: both receivers open")
	}

	applyLines(src, "rx_enable:1,false;")

	if src.ReceiverOpen(1) {
		t.Fatal("receiver 1 must read closed after rx_enable:1,false")
	}
	freq, mode, tx := src.GetReceiver(1)
	if freq != nil || mode != nil || tx {
		t.Fatalf("a closed slice keeps nothing: freq=%v mode=%v tx=%v", freq, mode, tx)
	}
	if src.GetSmeter(1, time.Now()) != nil {
		t.Fatal("a closed slice has no S-meter reading")
	}
	if f, _, _ := src.GetReceiver(0); !src.ReceiverOpen(0) || f == nil || *f != 14025000 {
		t.Fatal("closing slice 1 must leave slice 0 alone")
	}
}

// A new slice that reuses the number announces itself with rx_enable:true
// and its own vfo:/modulation:.
func TestRxEnableTrueReopens(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	applyLines(src, "vfo:1,0,7030000;rx_enable:1,true;", "rx_enable:1,false;")
	applyLines(src, "rx_enable:1,true;vfo:1,0,21025000;modulation:1,cw;")
	f, m, _ := src.GetReceiver(1)
	if !src.ReceiverOpen(1) || f == nil || *f != 21025000 || m == nil || *m != "CW" {
		t.Fatalf("reopened receiver: open=%v freq=%v mode=%v", src.ReceiverOpen(1), f, m)
	}
}

// A server that never sends rx_enable (older AetherSDR, other TCI servers)
// behaves as before: anything it has told us about is open.
func TestNoRxEnableMeansOpen(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	applyLines(src, "vfo:0,0,14074000;modulation:0,usb;")
	if !src.ReceiverOpen(0) {
		t.Fatal("a receiver with data and no rx_enable must read open")
	}
	if src.ReceiverOpen(1) {
		t.Fatal("a receiver the server never mentioned is not open")
	}
	applyLines(src, "rx_enable:x,false;rx_enable:0,maybe;")
	if !src.ReceiverOpen(0) {
		t.Fatal("an unparseable rx_enable must change nothing")
	}
}

// A slice closed while the agent was disconnected never gets an
// rx_enable:false; it just isn't in the next connection's burst.
func TestReconnectForgetsSlicesNotInTheNewBurst(t *testing.T) {
	src := NewTCISource("127.0.0.1", 40001)
	applyLines(src, "vfo:0,0,14025000;rx_enable:0,true;vfo:1,0,7030000;rx_enable:1,true;")
	src.setConnected(false)

	src.resetReceivers()
	src.setConnected(true)
	applyLines(src, "vfo:0,0,14025000;modulation:0,cw;rx_enable:0,true;ready;")

	if !src.ReceiverOpen(0) {
		t.Fatal("receiver 0 is in the new burst and must be open")
	}
	if src.ReceiverOpen(1) {
		t.Fatal("receiver 1 wasn't in the new burst and must not be open")
	}
	if f, _, _ := src.GetReceiver(1); f != nil {
		t.Fatalf("receiver 1's old frequency must be gone, got %d", *f)
	}
}

// The report: a closed slice reads as not connected even though the shared
// socket is up, so the server shows it offline instead of IN USE.
func TestSnapshotClosedSliceNotConnected(t *testing.T) {
	cfg := &Config{Radios: []RadioConfig{
		{ID: "a", Label: "Slice A", TCIHost: "127.0.0.1", TCIPort: 40001, TCIReceiver: 0},
		{ID: "b", Label: "Slice B", TCIHost: "127.0.0.1", TCIPort: 40001, TCIReceiver: 1},
	}}
	src := NewTCISource("127.0.0.1", 40001)
	src.setConnected(true)
	applyLines(src, "vfo:0,0,14025000;rx_enable:0,true;vfo:1,0,7030000;rx_enable:1,true;rx_enable:1,false;")
	sources := map[string]*TCISource{tciSourceKey("127.0.0.1", 40001): src}

	got := tciRadiosSnapshot(cfg, sources)
	if !got[0].Connected {
		t.Fatal("slice A is open and must report connected")
	}
	if got[1].Connected || got[1].FreqHz != nil {
		t.Fatalf("slice B is closed: connected=%v freq=%v", got[1].Connected, got[1].FreqHz)
	}
}
