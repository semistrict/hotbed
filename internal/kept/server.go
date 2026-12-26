package kept

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// hotbed-keep speaks to its run's worker over the run's private endpoint
// (cmdprogress.EnvVar), under Path:
//
//	POST /kept?id=ID           the command, as a shell line -> {"number": N}
//	POST /kept/N?offset=OFF    what it wrote from its byte OFF on
//	POST /kept/N/end?exit=CODE how it ended; no exit for a pipe, and
//	                           lost=WHY when the rest of what it wrote is
//	                           not here, cutoff=1 when it ended as its
//	                           pipe's reader left
//
// Each may be sent again when its answer was lost. A VM's hotbed-keep is as
// old as its boot, so the worker must go on answering these.
const Path = "/kept"

// maxPiece bounds the output one request carries.
const maxPiece = 1 << 20

// defaultReplyWriteTimeout bounds flushing a /kept reply so a guest that stops
// reading its socket cannot hold Admit's transfer guard for the HTTP server's
// full WriteTimeout (#20140). Every /kept reply is tiny (<1 KiB).
const defaultReplyWriteTimeout = 5 * time.Second

type started struct {
	Number int32 `json:"number"`
}

// Handler answers a run's hotbed-keep, at Path, keeping what it sends in Log.
type Handler struct {
	Log *Log
	// Started and Ended record a command kept, by its number and its caller's
	// own id, and how it ended. hotbed-keep hears of neither before it is
	// recorded: one that fails is told again, and so may be one whose answer
	// was lost.
	Started func(n int32, id, command string) error
	Ended   func(n int32, end End) error
	// Admit, when set, is asked before a request touches the log, once all of
	// it has come. It refuses it for now, or returns what to call once the
	// request is done with.
	Admit func() (done func(), err error)
	// ReplyWriteTimeout bounds flushing the HTTP reply while Admit's guard is
	// held. Zero defaults to defaultReplyWriteTimeout (5s).
	ReplyWriteTimeout time.Duration
}

func (h *Handler) replyWriteTimeout() time.Duration {
	if h.ReplyWriteTimeout > 0 {
		return h.ReplyWriteTimeout
	}
	return defaultReplyWriteTimeout
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed; use POST", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPiece))
	if err != nil {
		status := http.StatusServiceUnavailable // cut short: to be sent again
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			status = http.StatusRequestEntityTooLarge
		}
		http.Error(w, err.Error(), status)
		return
	}
	if h.Admit != nil {
		done, err := h.Admit()
		if err != nil {
			w.Header().Set("Retry-After", "1")
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer func() {
			// Flush the response before releasing the restart/migration guard
			// so hotbed-keep sees its answer before the worker re-execs, with
			// a short write deadline so an unread guest socket cannot pin the
			// guard for the server's full WriteTimeout (#20140).
			rc := http.NewResponseController(w)
			_ = rc.SetWriteDeadline(time.Now().Add(h.replyWriteTimeout()))
			_ = rc.Flush()
			done()
		}()
	}
	if strings.Trim(r.URL.Path, "/") == "" {
		h.start(w, r, string(body))
		return
	}
	number, rest, _ := strings.Cut(strings.Trim(r.URL.Path, "/"), "/")
	n, err := strconv.ParseInt(number, 10, 32)
	if err != nil || rest != "" && rest != "end" {
		http.Error(w, "no such kept command", http.StatusBadRequest)
		return
	}
	if rest == "end" {
		h.end(w, r, int32(n))
		return
	}
	off, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || off < 0 {
		http.Error(w, "offset: want the byte of the output the body starts at", http.StatusBadRequest)
		return
	}
	if err := h.Log.Append(int32(n), off, body); err != nil {
		refuse(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) start(w http.ResponseWriter, r *http.Request, command string) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "id: want one of the caller's own", http.StatusBadRequest)
		return
	}
	n, _, err := h.Log.Start(id, command)
	if err == nil && h.Started != nil {
		err = h.Started(n, id, Label(command))
	}
	if err != nil {
		refuse(w, err)
		return
	}
	data, _ := json.Marshal(started{Number: n})
	data = append(data, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

func (h *Handler) end(w http.ResponseWriter, r *http.Request, n int32) {
	q := r.URL.Query()
	end := End{Lost: Label(q.Get("lost")), CutOff: q.Get("cutoff") != ""}
	if exit := q.Get("exit"); exit != "" {
		v, err := strconv.ParseInt(exit, 10, 32)
		if err != nil {
			http.Error(w, "exit: want an exit status", http.StatusBadRequest)
			return
		}
		c := int32(v)
		end.Code = &c
	}
	_, err := h.Log.End(n, end)
	if (err == nil || end.Lost != "" && refusal(err) == http.StatusServiceUnavailable) && h.Ended != nil {
		// A log that cannot be written may be why the rest was lost: the run's
		// record is then what says so.
		err = h.Ended(n, end)
	}
	if err != nil {
		refuse(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// refuse says why the log did not take what it was sent.
func refuse(w http.ResponseWriter, err error) { http.Error(w, err.Error(), refusal(err)) }

// refusal is the status of a request the log did not take for err: the run
// has ended, it was never this log's, or (to be sent again) it could not be
// written.
func refusal(err error) int {
	switch _, wrong := errors.AsType[*wrongError](err); {
	case errors.Is(err, ErrClosed):
		return http.StatusConflict
	case wrong:
		return http.StatusBadRequest
	}
	return http.StatusServiceUnavailable
}
