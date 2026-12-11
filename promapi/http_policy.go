package promapi

import (
	"compress/gzip"
	"compress/zlib"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// RegisterQueries mounts the direct querier and the Prometheus frontend routes.
func (a *API) RegisterQueries(mux *http.ServeMux, prefix string) {
	direct := prefix + "/api/v1/"
	frontend := prefix + "/prometheus/api/v1/"
	mux.HandleFunc(direct+"read", func(w http.ResponseWriter, r *http.Request) { a.read(w, r, false) })
	mux.HandleFunc(frontend+"read", func(w http.ResponseWriter, r *http.Request) { a.read(w, r, true) })
	mux.HandleFunc(direct+"metadata", querierHTTP(func(w http.ResponseWriter, r *http.Request) {
		a.metadata(w, r, false)
	}, querierPolicy{getOnly: true}))
	mux.HandleFunc(frontend+"metadata", frontendHTTP(func(w http.ResponseWriter, r *http.Request) {
		a.metadata(w, r, true)
	}, true))
	mux.HandleFunc(direct+"query_exemplars", querierHTTP(a.queryExemplars, querierPolicy{}))
	mux.HandleFunc(frontend+"query_exemplars", querierHTTP(a.queryExemplars, querierPolicy{frontend: true}))
	mux.HandleFunc(direct+"query", querierHTTP(a.Query, querierPolicy{}))
	mux.HandleFunc(direct+"query_range", querierHTTP(a.QueryRange, querierPolicy{}))
	mux.HandleFunc(frontend+"query", frontendHTTP(func(w http.ResponseWriter, r *http.Request) {
		a.query(w, r, true)
	}, false))
	mux.HandleFunc(frontend+"query_range", frontendHTTP(func(w http.ResponseWriter, r *http.Request) {
		a.queryRange(w, r, true)
	}, false))
	mux.HandleFunc(direct+"format_query", querierHTTP(a.formatQuery, querierPolicy{flush: true}))
	mux.HandleFunc(frontend+"format_query", querierHTTP(func(w http.ResponseWriter, r *http.Request) {
		a.formatQueryRoute(w, r, true)
	}, querierPolicy{frontend: true, flush: true}))
}

func setQuerierCORS(header http.Header, origin string) {
	header.Set("Vary", "Origin")
	if origin != "" {
		header.Set("Access-Control-Allow-Origin", origin)
		header.Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, Origin")
		header.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		header.Set("Access-Control-Expose-Headers", "Date")
	}
}

// Frontend compression has a minimum entity size. An explicit refusal of
// identity makes the threshold one byte. Direct handlers choose the first
// supported native encoding offered by the caller, with gzip also available
// when the caller rejects identity.
const frontendGzipMinimum = 1400

func frontendHTTP(next http.HandlerFunc, getOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !prometheusMethod(w, r, getOnly) {
			return
		}
		if r.Header.Get(TenantHeader) == "" {
			writeFrontendResponse(w, r, writeMissingTenant)
			return
		}
		writeFrontendResponse(w, r, next)
	}
}

func writeFrontendResponse(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	w.Header().Add("Vary", "Accept-Encoding")
	minimum := gzipMinimum(strings.Join(r.Header.Values("Accept-Encoding"), ","))
	if minimum == 0 {
		next(w, r)
		return
	}
	out := &encodingWriter{ResponseWriter: w, encoding: "gzip", minimum: minimum}
	defer out.finish()
	next(out, r)
}

type querierPolicy struct {
	discovery bool
	flush     bool
	getOnly   bool
	frontend  bool
}

// A frontend can reject a missing tenant before forwarding to the native
// querier. That response uses frontend negotiation and carries no CORS headers.
func querierHTTP(next http.HandlerFunc, policy querierPolicy) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !prometheusMethod(w, r, policy.getOnly) {
			return
		}
		if policy.frontend && r.Header.Get(TenantHeader) == "" {
			writeFrontendResponse(w, r, writeMissingTenant)
			return
		}
		setQuerierCORS(w.Header(), r.Header.Get("Origin"))
		encoding := querierEncoding(strings.Join(r.Header.Values("Accept-Encoding"), ","))
		if encoding == "" {
			next(w, r)
			return
		}
		out := &encodingWriter{ResponseWriter: w, encoding: encoding, minimum: 1, flush: policy.discovery || policy.flush}
		defer out.finish()
		next(out, r)
	}
}

func prometheusMethod(w http.ResponseWriter, r *http.Request, getOnly bool) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodPost && !getOnly {
		return true
	}
	w.WriteHeader(http.StatusMethodNotAllowed)
	return false
}

func writeMissingTenant(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "no org id", http.StatusUnauthorized)
}

func querierEncoding(offer string) string {
	for token := range strings.SplitSeq(offer, ",") {
		switch encoding := strings.TrimSpace(token); encoding {
		case "gzip", "deflate":
			return encoding
		}
	}
	if gzipMinimum(offer) == 1 {
		return "gzip"
	}
	return ""
}

func gzipMinimum(offer string) int {
	quality := map[string]float64{}
	for token := range strings.SplitSeq(offer, ",") {
		coding, params, hasParams := strings.Cut(token, ";")
		coding = strings.ToLower(strings.TrimSpace(coding))
		if coding != "gzip" && coding != "identity" && coding != "*" {
			continue
		}
		q := 1.0
		if hasParams {
			param, value, ok := strings.Cut(params, "=")
			parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if !ok || strings.TrimSpace(param) != "q" || err != nil || !(parsed >= 0 && parsed <= 1) {
				continue
			}
			q = parsed
		}
		quality[coding] = q
	}
	gzipQuality, explicit := quality["gzip"]
	if !explicit {
		gzipQuality = quality["*"]
	}
	if gzipQuality == 0 {
		return 0
	}
	identity, explicit := quality["identity"]
	if !explicit {
		identity = 1
		if wildcard, ok := quality["*"]; ok {
			identity = wildcard
		}
	}
	if identity == 0 {
		return 1
	}
	return frontendGzipMinimum
}

type responseCompressor interface {
	io.WriteCloser
	Flush() error
}

type encodingWriter struct {
	http.ResponseWriter
	encoding   string
	minimum    int
	flush      bool
	status     int
	pending    []byte
	compressor responseCompressor
}

func (w *encodingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *encodingWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *encodingWriter) Write(p []byte) (int, error) {
	if w.compressor != nil {
		return w.compressor.Write(p)
	}
	if len(p)+len(w.pending) < w.minimum {
		w.pending = append(w.pending, p...)
		return len(p), nil
	}
	if w.Header().Get("Content-Type") == "" {
		body := p
		if len(w.pending) > 0 {
			body = w.pending
		}
		w.Header().Set("Content-Type", http.DetectContentType(body))
	}
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Encoding", w.encoding)
	if w.encoding == "gzip" {
		w.compressor = gzip.NewWriter(w.ResponseWriter)
	} else {
		w.compressor = zlib.NewWriter(w.ResponseWriter)
	}
	if w.status != 0 {
		w.ResponseWriter.WriteHeader(w.status)
	}
	if _, err := w.compressor.Write(w.pending); err != nil {
		return 0, err
	}
	w.pending = nil
	return w.compressor.Write(p)
}

func (w *encodingWriter) finish() error {
	if w.compressor != nil {
		if w.flush {
			_ = w.compressor.Flush()
		}
		return w.compressor.Close()
	}
	if w.status != 0 {
		w.ResponseWriter.WriteHeader(w.status)
	}
	if len(w.pending) > 0 {
		_, err := w.ResponseWriter.Write(w.pending)
		return err
	}
	return nil
}
