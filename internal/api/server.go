// Package api is the sandbox API's HTTP side: it takes requests, keeps the sandbox records (in Postgres from L2),
// and asks the runtime (Docker) to do the real work.
package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/RitikaxG/sandbox-lab/internal/runtime"
	"github.com/RitikaxG/sandbox-lab/internal/store"
)

// grace is decision 002 step 2: the time between SIGTERM and SIGKILL when a command is stopped.
const grace = 2 * time.Second

// Server keeps no sandbox state of its own (L2): every record is in Postgres, so a restarted API reads the same list.
type Server struct {
	rt runtime.Runtime
	db *store.Store
}

func New(rt runtime.Runtime, db *store.Store) *Server {
	return &Server{rt: rt, db: db}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sandboxes", s.create)
	mux.HandleFunc("GET /sandboxes", s.list)
	mux.HandleFunc("GET /sandboxes/{id}", s.get)
	mux.HandleFunc("POST /sandboxes/{id}/exec", s.exec)
	mux.HandleFunc("GET /sandboxes/{id}/terminal", s.terminal)
	mux.HandleFunc("DELETE /sandboxes/{id}", s.delete)
	return mux
}

type createReq struct {
	Image string   `json:"image"`
	Cmd   []string `json:"cmd"`
}

// create is L2's safe create (study notes 2026-12-17; Ritika's TS piece, 2026-12-18):
//
//  1. claim the client's Idempotency-Key and save the record as pending, in one transaction (store.Claim)
//  2. a request that lost the claim does no work: it answers with the saved record (200), even while pending
//  3. the winner starts the container, outside the transaction
//  4. the winner marks the record running (or failed) and answers 201
//
// A crash between 1 and 4 leaves a pending record; Repair finds it after a restart. No header = no claim: every
// request makes a new sandbox, as before L2.
func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	req := createReq{Image: "alpine", Cmd: []string{"sleep", "86400"}}
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "bad JSON: "+err.Error())
			return
		}
	}
	key := r.Header.Get("Idempotency-Key")

	sb := store.Sandbox{ID: newID(), Image: req.Image, Cmd: req.Cmd, State: store.Pending, CreatedAt: time.Now().UTC()}
	got, won, err := s.db.Claim(r.Context(), key, sb)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "save: "+err.Error())
		return
	}
	if !won {
		log.Printf("api: create key %q again -> %s (%s), no new container", key, got.ID, got.State)
		writeJSON(w, http.StatusOK, got)
		return
	}

	// The container is started even if this client goes away: a retry with the same key is waiting for this work.
	ctx := context.WithoutCancel(r.Context())
	out, err := s.start(ctx, sb)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, out)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// start makes and starts the container for a pending record, then saves the outcome. Repair uses it too.
func (s *Server) start(ctx context.Context, sb store.Sandbox) (store.Sandbox, error) {
	begin := time.Now()
	rid, err := s.rt.Create(ctx, runtime.Spec{SandboxID: sb.ID, Image: sb.Image, Cmd: sb.Cmd})
	ms := time.Since(begin).Milliseconds()
	sb.RuntimeID, sb.CreateMS = rid, ms

	if err != nil {
		// Half-made (created, not started): remove what exists, keep the record as failed.
		if rid != "" {
			_ = s.rt.Delete(ctx, rid)
		}
		sb.State, sb.Error = store.Failed, err.Error()
		if serr := s.db.MarkFailed(ctx, sb.ID, rid, ms, err.Error()); serr != nil {
			log.Printf("api: create %s: saving failed state: %v", sb.ID, serr)
		}
		log.Printf("api: create %s failed after %d ms: %v", sb.ID, ms, err)
		return sb, err
	}

	sb.BasePIDs = s.baseline(rid)
	if err := s.db.MarkRunning(ctx, sb.ID, rid, ms, sb.BasePIDs); err != nil {
		// The container runs but the record still says pending: Repair will mark it running after a restart.
		log.Printf("api: create %s: saving running state: %v", sb.ID, err)
		return sb, err
	}
	sb.State = store.Running
	log.Printf("api: create %s -> %s in %d ms", sb.ID, short(rid), ms)
	return sb, nil
}

// Repair runs once when the API starts, before it takes requests (study notes 2026-12-17, section 5). A pending
// record means the API stopped somewhere between saving the record and marking it running. The record can't say
// where, so it asks the runtime whether the container (always named after the ID) exists:
//
//	no container          start it, with the same ID, so the client's retry still finds it
//	running               mark the record running
//	anything else         (created, never started; exited) remove it and start it again
//
// L3 turns this one pass into a reconciler loop that also finds containers nothing records.
func (s *Server) Repair(ctx context.Context) error {
	pending, err := s.db.List(ctx, store.Pending)
	if err != nil {
		return err
	}
	for _, sb := range pending {
		rid, state, found, err := s.rt.Find(ctx, sb.ID)
		switch {
		case err != nil:
			log.Printf("repair: %s: find: %v (left pending)", sb.ID, err)
		case !found:
			log.Printf("repair: %s: pending, no container: starting it", sb.ID)
			s.start(ctx, sb)
		case state == "running":
			log.Printf("repair: %s: pending, container %s running: marking it running", sb.ID, short(rid))
			if err := s.db.MarkRunning(ctx, sb.ID, rid, sb.CreateMS, s.baseline(rid)); err != nil {
				log.Printf("repair: %s: %v", sb.ID, err)
			}
		default:
			log.Printf("repair: %s: pending, container %s is %s: removing it and starting again", sb.ID, short(rid), state)
			if err := s.rt.Delete(ctx, rid); err != nil {
				log.Printf("repair: %s: delete: %v (left pending)", sb.ID, err)
				continue
			}
			s.start(ctx, sb)
		}
	}
	log.Printf("repair: %d pending record(s) checked", len(pending))
	return nil
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	out, err := s.db.List(r.Context(), "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	sb, ok := s.lookup(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, sb)
}

// baseline records the sandbox's own processes (tini as PID 1 and the main program it starts), so a later
// stop can tell them from leftovers. tini may not have started the main program the instant Create returns,
// so it waits briefly for a child of PID 1.
func (s *Server) baseline(rid string) []int32 {
	for deadline := time.Now().Add(time.Second); ; {
		procs, err := s.rt.Processes(context.Background(), rid)
		if err != nil {
			log.Printf("api: baseline %s: %v", short(rid), err)
			return nil
		}
		var base []int32
		hasMain := false
		for _, p := range procs {
			if !strings.HasPrefix(p.Args, "ps ") {
				base = append(base, int32(p.PID))
				hasMain = hasMain || p.PPID == 1
			}
		}
		if hasMain || time.Now().After(deadline) {
			return base
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func pidSet(pids []int32) map[int]bool {
	m := make(map[int]bool, len(pids))
	for _, p := range pids {
		m[int(p)] = true
	}
	return m
}

type execReq struct {
	Cmd      []string `json:"cmd"`
	TimeoutS float64  `json:"timeout_s"` // 0 or absent = no time limit (a client disconnect still stops it)
	Stream   bool     `json:"stream"`    // true = output as it arrives, one JSON object per line, result last
	Sweep    bool     `json:"sweep"`     // decision 002 option D, for the flip: SIGKILL everything but PID 1 after
}

func (s *Server) exec(w http.ResponseWriter, r *http.Request) {
	sb, ok := s.lookup(w, r)
	if !ok {
		return
	}
	if sb.State != "running" {
		writeErr(w, http.StatusConflict, "sandbox is "+sb.State)
		return
	}
	var req execReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Cmd) == 0 {
		writeErr(w, http.StatusBadRequest, `body must be {"cmd": ["ls", "/"]}, optional "timeout_s": 5, "stream": true`)
		return
	}
	opts := runtime.ExecOpts{
		Timeout:  time.Duration(req.TimeoutS * float64(time.Second)),
		Grace:    grace,
		Baseline: pidSet(sb.BasePIDs),
		Sweep:    req.Sweep,
	}

	// r.Context() ends when the client goes away: the runtime then stops the command (stopped_by "disconnect").
	if !req.Stream {
		res, err := s.rt.Exec(r.Context(), sb.RuntimeID, req.Cmd, opts)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.logExec(sb.ID, req.Cmd, res)
		writeJSON(w, http.StatusOK, res)
		return
	}

	// Streaming: one JSON object per line, sent as soon as the output arrives; the result is the last line.
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	send := func(v any) {
		enc.Encode(v) // fails once the client is gone; the runtime finds out through r.Context()
		if flusher != nil {
			flusher.Flush()
		}
	}
	opts.Output = func(stream string, p []byte) { send(map[string]string{"stream": stream, "data": string(p)}) }
	res, err := s.rt.Exec(r.Context(), sb.RuntimeID, req.Cmd, opts)
	if err != nil {
		send(map[string]string{"error": err.Error()})
		return
	}
	s.logExec(sb.ID, req.Cmd, res)
	send(map[string]any{"result": res})
}

// termStart is the first message on a terminal connection.
type termStart struct {
	Cmd      []string `json:"cmd"`
	TimeoutS float64  `json:"timeout_s"` // 0 = no time limit (closing the connection still stops it)
	Rows     uint     `json:"rows"`      // first window size; 0 = Docker's default
	Cols     uint     `json:"cols"`
}

// terminal runs one command with a terminal over a WebSocket (Ritika, 2026-10-31: one connection for keys,
// output and resize). Client to API: the first message is termStart (JSON text); after that, binary messages are
// keys and text messages are {"resize": [rows, cols]}. API to client: binary messages are what the terminal shows;
// the last message is {"result": ...} or {"error": ...} (JSON text).
func (s *Server) terminal(w http.ResponseWriter, r *http.Request) {
	sb, ok := s.lookup(w, r)
	if !ok {
		return
	}
	if sb.State != "running" {
		writeErr(w, http.StatusConflict, "sandbox is "+sb.State)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept has already answered the client
	}
	defer c.CloseNow()

	var start termStart
	readCtx, cancelRead := context.WithTimeout(r.Context(), 10*time.Second)
	err = wsjson.Read(readCtx, c, &start)
	cancelRead()
	if err != nil || len(start.Cmd) == 0 {
		c.Close(websocket.StatusPolicyViolation, `first message must be {"cmd": ["sh"], "timeout_s": 0, "rows": 24, "cols": 80}`)
		return
	}

	// After the upgrade, Go's HTTP server no longer watches the connection (P18): r.Context() won't end when
	// the client goes. The read loop below is what notices, and it ends ctx (stopped_by "disconnect").
	ctx, gone := context.WithCancel(context.Background())
	defer gone()
	keys, keysIn := io.Pipe()
	resize := make(chan [2]uint)
	go func() {
		defer gone()
		defer keysIn.Close()
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				keysIn.Write(data)
				continue
			}
			var msg struct {
				Resize [2]uint `json:"resize"`
			}
			if json.Unmarshal(data, &msg) == nil && msg.Resize[0] > 0 {
				select {
				case resize <- msg.Resize:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	opts := runtime.ExecOpts{
		Timeout:  time.Duration(start.TimeoutS * float64(time.Second)),
		Grace:    grace,
		Baseline: pidSet(sb.BasePIDs),
		Tty:      true,
		Input:    keys,
		Size:     [2]uint{start.Rows, start.Cols},
		Resize:   resize,
		Output: func(_ string, p []byte) {
			c.Write(context.Background(), websocket.MessageBinary, p) // fails once the client is gone
		},
	}
	res, err := s.rt.Exec(ctx, sb.RuntimeID, start.Cmd, opts)
	if err != nil {
		wsjson.Write(context.Background(), c, map[string]string{"error": err.Error()})
		c.Close(websocket.StatusInternalError, "exec failed")
		return
	}
	s.logExec(sb.ID, start.Cmd, res)
	wsjson.Write(context.Background(), c, map[string]any{"result": res})
	c.Close(websocket.StatusNormalClosure, "")
}

func (s *Server) logExec(id string, cmd []string, res runtime.ExecResult) {
	log.Printf("api: exec %s %q -> exit %d, stopped_by %s, stop %d ms, %d leaks",
		id, strings.Join(cmd, " "), res.ExitCode, res.StoppedBy, res.StopMS, len(res.Leaks))
}

// delete is L0's delete with the records in Postgres: mark deleting, remove the container, remove the record.
// Two deletes of the same sandbox at once are one of L2's break tests.
func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	sb, ok := s.lookup(w, r)
	if !ok {
		return
	}
	if err := s.db.SetState(r.Context(), sb.ID, store.Deleting); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sb.RuntimeID != "" {
		if err := s.rt.Delete(r.Context(), sb.RuntimeID); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if err := s.db.Delete(r.Context(), sb.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	log.Printf("api: delete %s", sb.ID)
	w.WriteHeader(http.StatusNoContent)
}

// lookup reads the record named in the path; if there is none (or the read fails) it answers the client itself.
func (s *Server) lookup(w http.ResponseWriter, r *http.Request) (store.Sandbox, bool) {
	sb, err := s.db.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "no such sandbox")
		return sb, false
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return sb, false
	}
	return sb, true
}

func newID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
