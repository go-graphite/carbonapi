package promwire

import (
	"bytes"
	"encoding/hex"
	"slices"
	"testing"
)

func TestScalarSelectRequest(t *testing.T) {
	r := SelectRequest{Tenant: "demo", Matchers: []Matcher{{Name: "__name__", Value: "demo_temperature_celsius", Type: "="}}, Start: 700121, End: 1000120}
	const want = "0801120464656d6f1a270a085f5f6e616d655f5f121864656d6f5f74656d70657261747572655f63656c736975731a013d20d9dd2a28b8853d"
	if got := hex.EncodeToString(EncodeSelectRequest(r)); got != want {
		t.Errorf("select request %s, want %s", got, want)
	}
}

func TestReadScalarSelectResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wire   string
		labels []Label
		want   []Sample
	}{
		{
			name:   "packed",
			wire:   "0801123c0a240a085f5f6e616d655f5f121864656d6f5f74656d70657261747572655f63656c736975731a0200022210000000000000f43f0000000000000c40",
			labels: []Label{{Name: "__name__", Value: "demo_temperature_celsius"}},
			want:   []Sample{{Timestamp: 0, Value: 1.25}, {Timestamp: 1, Value: 3.5}},
		},
		{
			name: "legacy point messages",
			wire: "08011223121409000000000000f43f10fbffffffffffffffff01120b090000000000000c401008",
			want: []Sample{{Timestamp: -5, Value: 1.25}, {Timestamp: 8, Value: 3.5}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := hex.DecodeString(tc.wire)
			if err != nil {
				t.Fatal(err)
			}
			var got []Series
			if err := ReadSelectResponse(bytes.NewReader(b), func(s Series) error {
				got = append(got, s)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || !slices.Equal(got[0].Labels, tc.labels) || !slices.Equal(got[0].Samples, tc.want) {
				t.Errorf("select response %+v, want one series with labels %v and samples %v", got, tc.labels, tc.want)
			}
		})
	}
}

func TestRejectMalformedSelectResponse(t *testing.T) {
	for _, wire := range []string{
		"", "0804", "1200", "08011205", "0801128180808001", "080112041a0180", "08011206220400000000",
		"080112161a020200221000000000000000000000000000000000", // repeated packed timestamp
	} {
		b, err := hex.DecodeString(wire)
		if err != nil {
			t.Fatal(err)
		}
		if err := ReadSelectResponse(bytes.NewReader(b), func(Series) error { return nil }); err == nil {
			t.Errorf("accepted malformed select response %q", wire)
		}
	}
}

func TestDiscoverySelectRequest(t *testing.T) {
	// v1, tenant "demo", bounds 1..2, labels-only series, federation marker.
	series := SelectRequest{Tenant: "demo", Start: 1, End: 2, LabelsOnly: true, FederatedDiscovery: true}
	const wantSeries = "0801120464656d6f2001280238015a06736572696573800101"
	if got := hex.EncodeToString(EncodeSelectRequest(series)); got != wantSeries {
		t.Errorf("series request %s, want %s", got, wantSeries)
	}
	label := SelectRequest{Tenant: "demo", Start: 1, End: 2, Label: "room"}
	const wantLabel = "0801120464656d6f200128024204726f6f6d"
	if got := hex.EncodeToString(EncodeSelectRequest(label)); got != wantLabel {
		t.Errorf("label request %s, want %s", got, wantLabel)
	}
}

func TestReadLabelResponse(t *testing.T) {
	b, err := hex.DecodeString("08011a04776573741a0465617374")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := ReadLabelResponse(bytes.NewReader(b), func(v string) error {
		got = append(got, v)
		return nil
	}); err != nil || !slices.Equal(got, []string{"west", "east"}) {
		t.Fatalf("read label frames %q, err %v", got, err)
	}
	for _, malformed := range [][]byte{b[:len(b)-1], {8, 1, 18, 0}, {8, 2}} {
		if err := ReadLabelResponse(bytes.NewReader(malformed), func(string) error { return nil }); err == nil {
			t.Errorf("accepted malformed label response %x", malformed)
		}
	}
}
