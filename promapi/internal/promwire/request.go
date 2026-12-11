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
	JoinLabels         []string
	JoinKeys           []string
	JoinSeriesLimit    uint32
	JoinPeer           bool
	Aggregate          SelectAggregate
}

type AggregateOp uint8

const (
	AggregateNone AggregateOp = iota
	AggregateSum
	AggregateCount
	AggregateMin
	AggregateMax
)

// SelectAggregate describes the inclusive evaluation grid. A zero step
// represents one instant. MQEOrder asks the backend to keep group order.
type SelectAggregate struct {
	Op         AggregateOp
	Grouping   []string
	Without    bool
	Start, End int64
	Step       int64
	Lookback   int64
	MQEOrder   bool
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
	for _, name := range r.JoinLabels {
		b = appendString(b, 17, name)
	}
	for _, key := range r.JoinKeys {
		b = appendString(b, 18, key)
	}
	if r.JoinSeriesLimit != 0 {
		b = appendInt(b, 19, int64(r.JoinSeriesLimit))
	}
	if r.JoinPeer {
		b = appendInt(b, 20, 1)
	}
	if a := r.Aggregate; a.Op != AggregateNone {
		b = appendInt(b, 21, int64(a.Op))
		for _, name := range a.Grouping {
			b = appendString(b, 22, name)
		}
		if a.Without {
			b = appendInt(b, 23, 1)
		}
		b = appendInt(b, 24, a.Start)
		b = appendInt(b, 25, a.End)
		b = appendInt(b, 26, a.Step)
		b = appendInt(b, 27, a.Lookback)
		if a.MQEOrder {
			b = appendInt(b, 28, 1)
		}
	}
	return b
}
