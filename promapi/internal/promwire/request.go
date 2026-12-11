package promwire

const ContentType = "application/x-carbon-prometheus-protobuf"
const version = 1

type Matcher struct{ Name, Value, Type string }

// SelectRequest asks for samples or discovery data within inclusive millisecond bounds.
type SelectRequest struct {
	Tenant             string
	Matchers           []Matcher
	Start, End         int64
	LabelsOnly         bool
	Label              string
	FederatedDiscovery bool
	KeepSourceSeries   bool
	AcceptXOR          bool
}

func EncodeSelectRequest(r SelectRequest) []byte {
	b := appendInt(nil, 1, version)
	b = appendString(b, 2, r.Tenant)
	for _, m := range r.Matchers {
		matcher := appendString(nil, 1, m.Name)
		matcher = appendString(matcher, 2, m.Value)
		matcher = appendString(matcher, 3, m.Type)
		b = appendBytes(b, 3, matcher)
	}
	b = appendInt(b, 4, r.Start)
	b = appendInt(b, 5, r.End)
	if r.LabelsOnly {
		b = appendInt(b, 7, 1)
		b = appendString(b, 11, "series")
	}
	if r.Label != "" {
		b = appendString(b, 8, r.Label)
	}
	if r.FederatedDiscovery {
		b = appendInt(b, 16, 1)
	}
	return b
}
