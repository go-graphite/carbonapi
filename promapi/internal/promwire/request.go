package promwire

const ContentType = "application/x-carbon-prometheus-protobuf"
const version = 1
const windowVersion = 4
const selectWindow = 2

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
	MaxChunkBytes      int64 // HTTP header, applied to the original source chunks.
	JoinLabels         []string
	JoinKeys           []string
	JoinSeriesLimit    uint32
	JoinPeer           bool
	Aggregate          SelectAggregate
	Range              SelectRange
}

// SelectRange describes the inclusive grid of a range function's input
// windows. Start and End on SelectRequest remain the raw fetch bounds.
type SelectRange struct {
	Function   string
	Start, End int64
	Step       int64
	Width      int64
	RateInfo   bool // Request the names needed for possible-non-counter annotations.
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
	wireVersion := int64(version)
	if r.Range.Function != "" {
		wireVersion = windowVersion
	}
	b := appendInt(nil, 1, wireVersion)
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
	if grid := r.Range; grid.Function != "" {
		b = appendInt(b, 9, grid.Step)
		b = appendInt(b, 10, grid.Width)
		b = appendString(b, 11, grid.Function)
		if grid.RateInfo {
			// Match the backend's canonical signed encoding.
			b = appendInt(b, 12, 0)
		}
		b = appendInt(b, 13, selectWindow)
		b = appendInt(b, 14, grid.Start)
		b = appendInt(b, 15, grid.End)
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
	if r.Range.RateInfo {
		b = appendInt(b, 29, 1)
	}
	return b
}
