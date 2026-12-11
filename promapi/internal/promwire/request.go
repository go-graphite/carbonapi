package promwire

const ContentType = "application/x-carbon-prometheus-protobuf"
const version = 1

type Matcher struct{ Name, Value, Type string }

// SelectRequest asks for raw float samples within inclusive millisecond bounds.
type SelectRequest struct {
	Tenant     string
	Matchers   []Matcher
	Start, End int64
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
	return appendInt(b, 5, r.End)
}
