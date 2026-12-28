//go:build linux

package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestTunNetworkEventSourceReconnectSchedulesAuthoritativeResync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var attempts atomic.Int32
	var resyncs atomic.Int32
	done := make(chan struct{})
	source := func(ctx context.Context, _ tunNetworkEventNotifyFunc, ready tunNetworkEventReadyFunc) error {
		attempt := attempts.Add(1)
		ready()
		if attempt == 1 {
			return errors.New("simulated watcher loss")
		}
		close(done)
		<-ctx.Done()
		return ctx.Err()
	}
	notify := func(trigger tunRevalidationTrigger) {
		if trigger == tunRevalidationTriggerSourceResync {
			resyncs.Add(1)
		}
	}

	go retryTunNetworkEventSourceWithBackoff(ctx, "test", source, notify, time.Millisecond, time.Millisecond)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("event source did not reconnect")
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("event source attempts=%d, want 2", got)
	}
	if got := resyncs.Load(); got != 2 {
		t.Fatalf("authoritative resync notifications=%d, want one after each successful subscription", got)
	}
}

func TestTunRevalidationSourceResyncReprovesSameGeneration(t *testing.T) {
	fingerprint := tunUplinkFingerprint{Interface: "wlan0", InterfaceIndex: 3, Gateway: "192.0.2.1", Addresses: "192.0.2.55/24"}
	verifyCalls := 0
	runtime := newTunRevalidationRuntime(
		func(context.Context) (tunRevalidationObservation, error) {
			return tunRevalidationObservation{fingerprint: fingerprint}, nil
		},
		func(context.Context, tunRevalidationObservation) error {
			verifyCalls++
			return nil
		},
	)
	runtime.Initialize(context.Background())
	if verifyCalls != 1 {
		t.Fatalf("initialize verifier calls=%d, want 1", verifyCalls)
	}
	runtime.Revalidate(context.Background(), tunRevalidationTriggerSourceResync)
	if verifyCalls != 2 {
		t.Fatalf("source resync verifier calls=%d, want 2", verifyCalls)
	}
}

func TestTunNetworkManagerActiveConnectionStateChangedSchedulesAuthoritativeReproof(t *testing.T) {
	signal := &dbus.Signal{
		Sender: ":1.42",
		Path:   dbus.ObjectPath("/org/freedesktop/NetworkManager/ActiveConnection/7"),
		Name:   networkManagerActiveInterface + "." + networkManagerActiveStateChanged,
		Body:   []any{uint32(2), uint32(1)},
	}
	trigger, ok := tunNetworkManagerActiveSignalTrigger(signal)
	if !ok {
		t.Fatal("NetworkManager active-connection StateChanged was ignored")
	}
	if trigger != tunRevalidationTriggerSourceResync {
		t.Fatalf("trigger=%q, want authoritative source resync", trigger)
	}

	for _, invalid := range []*dbus.Signal{
		nil,
		{Path: signal.Path, Name: signal.Name, Body: []any{uint32(2)}},
		{Path: dbus.ObjectPath("/org/freedesktop/NetworkManager/Devices/7"), Name: signal.Name, Body: signal.Body},
		{Path: signal.Path, Name: "org.freedesktop.NetworkManager.Device.StateChanged", Body: []any{uint32(100), uint32(30), uint32(0)}},
		{Path: signal.Path, Name: signal.Name, Body: []any{"activated", uint32(1)}},
	} {
		if trigger, ok := tunNetworkManagerActiveSignalTrigger(invalid); ok || trigger != "" {
			t.Fatalf("invalid signal %#v produced trigger=%q ok=%v", invalid, trigger, ok)
		}
	}
}

func TestNetworkServiceTransitionsRecheckUnchangedUplink(t *testing.T) {
	for _, service := range []string{"org.freedesktop.resolve1", "org.freedesktop.NetworkManager"} {
		t.Run(service, func(t *testing.T) {
			available := true
			runtime := newTunEvidenceRevalidationRuntime(func(context.Context) (tunReconciliationRound, error) {
				mandatory := issue262ProvenMandatoryEvidence()
				if !available && service == "org.freedesktop.resolve1" {
					mandatory.ResolvedDNS = tunLocalProofUnknown
				} else if !available {
					mandatory.NetworkManager = tunLocalProofUnknown
				}
				return tunReconciliationRound{
					NetworkSessionID: "session-example",
					Fingerprint:      tunUplinkFingerprint{Interface: "wlan0", InterfaceIndex: 2},
					Evidence:         tunEvidenceSet{Mandatory: mandatory, Probes: issue262HealthyProbeEvidence()},
				}, nil
			}, nil)
			runtime.PrepareInitialize()
			if got := runtime.RunEvidenceRound(context.Background(), tunRevalidationTriggerInitial, 1); got.Kind != tunDecisionVerified {
				t.Fatalf("initial verification failed: %#v", got)
			}
			for _, step := range []struct {
				old, next string
				want      tunReconciliationDecisionKind
			}{
				{":1.20", "", tunDecisionRetry},
				{"", ":1.21", tunDecisionVerified},
				{":1.21", ":1.22", tunDecisionVerified},
			} {
				available = step.next != ""
				trigger, ok := tunNetworkServiceOwnerTrigger(&dbus.Signal{
					Sender: "org.freedesktop.DBus",
					Path:   "/org/freedesktop/DBus",
					Name:   "org.freedesktop.DBus.NameOwnerChanged",
					Body:   []any{service, step.old, step.next},
				})
				if !ok || trigger != tunRevalidationTriggerSourceResync {
					t.Fatalf("service transition missed: %#v", step)
				}
				got := runtime.RunEvidenceRound(context.Background(), trigger, 1)
				if got.Kind != step.want || got.Disposition != nil || runtime.Health().NetworkGeneration != 1 {
					t.Fatalf("service-only transition %#v: unexpected decision %#v", step, got)
				}
			}
		})
	}
}

func TestNetworkServiceOwnerTriggerRejectsUnrelatedAndMalformedSignals(t *testing.T) {
	signal := dbus.Signal{
		Sender: "org.freedesktop.DBus",
		Path:   "/org/freedesktop/DBus",
		Name:   "org.freedesktop.DBus.NameOwnerChanged",
		Body:   []any{"org.freedesktop.resolve1", ":1.2", ""},
	}
	for _, invalid := range []*dbus.Signal{
		nil,
		{Sender: ":1.4", Path: signal.Path, Name: signal.Name, Body: signal.Body},
		{Sender: signal.Sender, Path: "/", Name: signal.Name, Body: signal.Body},
		{Sender: signal.Sender, Path: signal.Path, Name: "org.freedesktop.DBus.NameLost", Body: signal.Body},
		{Sender: signal.Sender, Path: signal.Path, Name: signal.Name, Body: []any{"org.freedesktop.resolve1.extra", "", ":1.7"}},
		{Sender: signal.Sender, Path: signal.Path, Name: signal.Name, Body: []any{"org.freedesktop.resolve1", "", ""}},
		{Sender: signal.Sender, Path: signal.Path, Name: signal.Name, Body: []any{"org.freedesktop.resolve1", ":1.2", uint32(1)}},
		{Sender: signal.Sender, Path: signal.Path, Name: signal.Name, Body: signal.Body[:2]},
	} {
		if trigger, ok := tunNetworkServiceOwnerTrigger(invalid); ok || trigger != "" {
			t.Fatalf("invalid service signal %#v produced trigger=%q", invalid, trigger)
		}
	}
}
