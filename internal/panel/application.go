// Package panel serves the temporary setup page and two local control sockets.
// Start it once alongside playback, with an application implementing Admin[Form]
// and Agent. Each listener receives only its own interface.
//
//	service, err := panel.Start(panel.Options{DataDir: dir, Assets: assets}, app, app)
//	if err != nil {
//		return err
//	}
//	defer service.Close()
//
// The browser posts its code to /api/pair, then sends X-CSRF-Token on each POST.
// GET /api/status restores the token in that header for an existing session.
package panel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
)

// Change is decoded into the application's setup form or the narrower AgentDraft.
// Apply must check the revision, permissions and request ID in the same transaction
// as the change. A repeated ID must return the original result or ErrConflict.
type Change[D any] struct {
	RequestID    string `json:"request_id"`
	BaseRevision string `json:"base_revision"`
	Draft        *D     `json:"draft"`
}

// Admin returns public views only. Application error text never crosses the wire.
type Admin[D any] interface {
	AdminStatus(context.Context) (any, error)
	AdminPreview(context.Context, Change[D]) (any, error)
	AdminTest(context.Context, Change[D]) (any, error)
	AdminApply(context.Context, Change[D]) (any, error)
}

var (
	ErrInvalid     = errors.New("invalid setup request")
	ErrDenied      = errors.New("operation not permitted")
	ErrConflict    = errors.New("revision or request ID conflict")
	ErrUnavailable = errors.New("setup service unavailable")
	ErrListen      = errors.New("cannot open the setup listener. Check the address and port")
)

var revisionID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$`)

func adminAPI[D any](app Admin[D]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/status" {
			view, err := app.AdminStatus(r.Context())
			respond(w, view, err)
			return
		}
		var call func(context.Context, Change[D]) (any, error)
		switch r.URL.Path {
		case "/api/preview":
			call = app.AdminPreview
		case "/api/test":
			call = app.AdminTest
		case "/api/apply":
			call = app.AdminApply
		default:
			reject(w, http.StatusNotFound)
			return
		}
		var change Change[D]
		if !readJSON(w, r, 128<<10, &change) {
			return
		}
		if !change.Valid() {
			reject(w, http.StatusBadRequest)
			return
		}
		view, err := call(r.Context(), change)
		respond(w, view, err)
	}
}

func (change Change[D]) Valid() bool {
	return change.Draft != nil && revisionID.MatchString(change.RequestID) && revisionID.MatchString(change.BaseRevision)
}

func decodeJSON(in io.Reader, dst any) error {
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		if err == nil {
			return ErrInvalid
		}
		return err
	}
	return nil
}

func readJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	if r.Method != http.MethodPost {
		reject(w, http.StatusMethodNotAllowed)
		return false
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Encoding") != "" {
		reject(w, http.StatusUnsupportedMediaType)
		return false
	}
	if r.ContentLength > limit {
		// Drain small overruns without decoding them. Otherwise a connection
		// closing during the last write can hide the 413 from the browser.
		if r.ContentLength <= 2*limit && r.Header.Get("Expect") == "" {
			_, _ = io.CopyN(io.Discard, r.Body, r.ContentLength)
		}
		reject(w, http.StatusRequestEntityTooLarge)
		return false
	}
	err = decodeJSON(http.MaxBytesReader(w, r.Body, limit), dst)
	if err == nil {
		if r.Context().Err() != nil {
			reject(w, http.StatusRequestTimeout)
			return false
		}
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		reject(w, http.StatusRequestEntityTooLarge)
	} else {
		reject(w, http.StatusBadRequest)
	}
	return false
}

func reject(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": http.StatusText(status)})
}

func respond(w http.ResponseWriter, view any, err error) {
	switch {
	case err == nil:
		data, err := json.Marshal(view)
		if err != nil {
			reject(w, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	case errors.Is(err, ErrInvalid):
		reject(w, http.StatusBadRequest)
	case errors.Is(err, ErrDenied):
		reject(w, http.StatusForbidden)
	case errors.Is(err, ErrConflict):
		reject(w, http.StatusConflict)
	case errors.Is(err, ErrListen):
		reject(w, http.StatusBadGateway)
	default:
		reject(w, http.StatusServiceUnavailable)
	}
}
