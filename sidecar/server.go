// Package sidecar serves luns core to the Electron GUI over a WebSocket on
// 127.0.0.1. Every connection must present the per-launch token in the
// X-Luns-Token header, and browser connections must come from an allowed origin.
package sidecar

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/NovelAI/luns/core"
	"github.com/NovelAI/luns/core/api"
	"github.com/NovelAI/luns/sidecar/protocol"
)

// Version is the sidecar version reported by hello.
var Version = "dev"

// Server handles WebSocket connections from the GUI.
type Server struct {
	c           *core.Core
	token       string
	origins     []string
	log         *slog.Logger
	diagnostics func() string
	shellEnvErr string
}

// Options configures a Server.
type Options struct {
	Token   string
	Origins []string
	Logger  *slog.Logger
	// Diagnostics returns text for the "copy diagnostics" action.
	Diagnostics   func() string
	ShellEnvError string
}

// New creates a Server for a Core.
func New(c *core.Core, o Options) *Server {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Diagnostics == nil {
		o.Diagnostics = func() string { return "" }
	}
	return &Server{c: c, token: o.Token, origins: o.Origins, log: o.Logger, diagnostics: o.Diagnostics, shellEnvErr: o.ShellEnvError}
}

// Handler serves /ws and /healthz.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/ws", s.serveWS)
	return mux
}

func (s *Server) authorized(r *http.Request) bool {
	got := r.Header.Get("X-Luns-Token")
	return s.token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func (s *Server) serveWS(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if o := r.Header.Get("Origin"); o != "" && !slices.Contains(s.origins, o) {
		s.log.Warn("rejected origin", "origin", o)
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	ws.SetReadLimit(32 << 20)
	ctx, cancel := context.WithCancel(r.Context())
	cn := &conn{
		s: s, ws: ws, ctx: ctx, cancel: cancel,
		views: map[api.ViewID]bool{}, details: map[api.DetailID]bool{}, logs: map[api.LogID]bool{},
		execs: map[api.ExecID]uint32{}, channels: map[uint32]api.ExecID{}, drains: map[api.DrainID]bool{},
	}
	cn.run()
}

// conn is one GUI window. Views, details, logs, and exec sessions belong to
// the connection and close with it. Port-forwards are global and survive a
// window reload.
type conn struct {
	s      *Server
	ws     *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	views    map[api.ViewID]bool
	details  map[api.DetailID]bool
	logs     map[api.LogID]bool
	execs    map[api.ExecID]uint32
	channels map[uint32]api.ExecID
	drains   map[api.DrainID]bool
	nextChan uint32
}

func (cn *conn) run() {
	defer cn.cleanup()
	events, unsubscribe := cn.s.c.Subscribe()
	defer unsubscribe()
	go func() {
		for {
			select {
			case <-cn.ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					return
				}
				if cn.wants(ev) {
					cn.writeJSON(protocol.EventMessage{Event: ev})
				}
			}
		}
	}()
	for {
		typ, data, err := cn.ws.Read(cn.ctx)
		if err != nil {
			return
		}
		if typ == websocket.MessageBinary {
			cn.handleBinary(data)
			continue
		}
		var req protocol.Request
		if err := json.Unmarshal(data, &req); err != nil {
			cn.writeJSON(protocol.Response{ID: 0, Error: &api.Error{Kind: api.ErrInvalid, Message: "bad request: " + err.Error()}})
			continue
		}
		go cn.handle(req)
	}
}

func (cn *conn) cleanup() {
	cn.cancel()
	cn.mu.Lock()
	views, details, logs, execs := cn.views, cn.details, cn.logs, cn.execs
	cn.mu.Unlock()
	for id := range views {
		cn.s.c.CloseView(id)
	}
	for id := range details {
		cn.s.c.CloseDetail(id)
	}
	for id := range logs {
		cn.s.c.CloseLog(id)
	}
	for id := range execs {
		cn.s.c.CloseExec(id)
	}
	_ = cn.ws.Close(websocket.StatusNormalClosure, "")
}

// wants filters per-connection events to the resources this connection owns.
func (cn *conn) wants(ev api.Event) bool {
	cn.mu.Lock()
	defer cn.mu.Unlock()
	switch ev.Type {
	case api.EvViewStatus:
		return cn.views[ev.ViewStatus.ID]
	case api.EvViewChanged:
		return cn.views[ev.ViewChanged.ID]
	case api.EvDetail:
		return cn.details[ev.Detail.ID]
	case api.EvLogStatus:
		return cn.logs[ev.LogStatus.ID]
	case api.EvExecStatus:
		_, ok := cn.execs[ev.ExecStatus.ID]
		return ok
	}
	return true
}

func (cn *conn) writeJSON(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		cn.s.log.Error("marshal", "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(cn.ctx, 30*time.Second)
	defer cancel()
	if err := cn.ws.Write(ctx, websocket.MessageText, b); err != nil {
		cn.cancel()
	}
}

func (cn *conn) writeBinary(typ byte, ch uint32, payload []byte) {
	buf := make([]byte, 5+len(payload))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], ch)
	copy(buf[5:], payload)
	ctx, cancel := context.WithTimeout(cn.ctx, 30*time.Second)
	defer cancel()
	if err := cn.ws.Write(ctx, websocket.MessageBinary, buf); err != nil {
		cn.cancel()
	}
}

func (cn *conn) handleBinary(data []byte) {
	if len(data) < 5 || data[0] != protocol.FrameExecInput {
		return
	}
	ch := binary.BigEndian.Uint32(data[1:5])
	cn.mu.Lock()
	id, ok := cn.channels[ch]
	cn.mu.Unlock()
	if ok {
		_ = cn.s.c.ExecInput(id, data[5:])
	}
}

func (cn *conn) handle(req protocol.Request) {
	res, err := cn.dispatch(req)
	resp := protocol.Response{ID: req.ID, Result: res}
	if err != nil {
		var ae *api.Error
		if !errors.As(err, &ae) {
			ae = &api.Error{Kind: api.ErrInternal, Message: err.Error()}
		}
		resp.Result = nil
		resp.Error = ae
	}
	cn.writeJSON(resp)
}

func decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, &api.Error{Kind: api.ErrInvalid, Message: "bad params: " + err.Error()}
	}
	return v, nil
}

func (cn *conn) dispatch(req protocol.Request) (any, error) {
	c := cn.s.c
	ctx, cancel := context.WithTimeout(cn.ctx, 5*time.Minute)
	defer cancel()
	p := req.Params
	switch req.Method {
	case protocol.MHello:
		return protocol.HelloResult{Version: Version, Contexts: c.Contexts(), Config: c.Config(), PortForwards: c.PortForwards(), ShellEnvError: cn.s.shellEnvErr}, nil
	case protocol.MContexts:
		return c.Contexts(), nil
	case protocol.MConnect, protocol.MDisconnect, protocol.MRetryNow, protocol.MCancelAuth:
		a, err := decode[protocol.ContextParams](p)
		if err != nil {
			return nil, err
		}
		switch req.Method {
		case protocol.MConnect:
			return nil, c.Connect(a.Context)
		case protocol.MDisconnect:
			c.Disconnect(a.Context)
		case protocol.MRetryNow:
			c.RetryNow(a.Context)
		case protocol.MCancelAuth:
			c.CancelAuth(a.Context)
		}
		return nil, nil
	case protocol.MConnectAll:
		c.ConnectAll()
		return nil, nil
	case protocol.MResources:
		a, err := decode[protocol.ContextParams](p)
		if err != nil {
			return nil, err
		}
		return c.Resources(ctx, a.Context)
	case protocol.MOpenView:
		a, err := decode[protocol.OpenViewParams](p)
		if err != nil {
			return nil, err
		}
		// Register before opening so the first status event is not filtered out.
		id, err := cn.openView(a.Spec)
		return id, err
	case protocol.MUpdateView:
		a, err := decode[protocol.UpdateViewParams](p)
		if err != nil {
			return nil, err
		}
		return nil, c.UpdateView(a.ID, a.Spec)
	case protocol.MCloseView:
		a, err := decode[protocol.ViewIDParams](p)
		if err != nil {
			return nil, err
		}
		cn.mu.Lock()
		delete(cn.views, a.ID)
		cn.mu.Unlock()
		c.CloseView(a.ID)
		return nil, nil
	case protocol.MViewStatus:
		a, err := decode[protocol.ViewIDParams](p)
		if err != nil {
			return nil, err
		}
		return c.ViewStatus(a.ID)
	case protocol.MWindow:
		a, err := decode[protocol.WindowParams](p)
		if err != nil {
			return nil, err
		}
		return c.Window(a.ID, a.Offset, a.Limit)
	case protocol.MGet:
		a, err := decode[protocol.RefParams](p)
		if err != nil {
			return nil, err
		}
		return c.Get(ctx, a.Ref)
	case protocol.MOpenDetail:
		a, err := decode[protocol.RefParams](p)
		if err != nil {
			return nil, err
		}
		id, err := c.OpenDetail(a.Ref)
		if err == nil {
			cn.mu.Lock()
			cn.details[id] = true
			cn.mu.Unlock()
			// The first event may have been published before registration.
			if ev := c.DetailSnapshot(id); ev != nil {
				go cn.writeJSON(protocol.EventMessage{Event: api.Event{Type: api.EvDetail, Detail: ev}})
			}
		}
		return id, err
	case protocol.MCloseDetail:
		a, err := decode[protocol.DetailIDParams](p)
		if err != nil {
			return nil, err
		}
		cn.mu.Lock()
		delete(cn.details, a.ID)
		cn.mu.Unlock()
		c.CloseDetail(a.ID)
		return nil, nil
	case protocol.MCreate:
		a, err := decode[protocol.CreateParams](p)
		if err != nil {
			return nil, err
		}
		return c.Create(ctx, a.Context, a.Manifest), nil
	case protocol.MEdit:
		a, err := decode[protocol.EditParams](p)
		if err != nil {
			return nil, err
		}
		return c.Edit(ctx, a.Ref, a.Manifest, a.Confirm), nil
	case protocol.MDelete, protocol.MEvict:
		a, err := decode[protocol.ConfirmRefParams](p)
		if err != nil {
			return nil, err
		}
		if req.Method == protocol.MDelete {
			return nil, c.Delete(ctx, a.Ref, a.Confirm)
		}
		return nil, c.Evict(ctx, a.Ref, a.Confirm)
	case protocol.MScale:
		a, err := decode[protocol.ScaleParams](p)
		if err != nil {
			return nil, err
		}
		return nil, c.Scale(ctx, a.Ref, a.Replicas, a.Confirm)
	case protocol.MRestart:
		a, err := decode[protocol.RefParams](p)
		if err != nil {
			return nil, err
		}
		return nil, c.Restart(ctx, a.Ref)
	case protocol.MCordon:
		a, err := decode[protocol.CordonParams](p)
		if err != nil {
			return nil, err
		}
		return nil, c.Cordon(ctx, a.Context, a.Node, a.Cordon)
	case protocol.MDrain:
		a, err := decode[protocol.DrainParams](p)
		if err != nil {
			return nil, err
		}
		if a.Options != nil {
			return c.DrainWithOptions(ctx, a.Context, a.Node, *a.Options, a.Confirm)
		}
		return c.Drain(ctx, a.Context, a.Node, a.Confirm)
	case protocol.MCancelDrain:
		a, err := decode[protocol.DrainIDParams](p)
		if err != nil {
			return nil, err
		}
		c.CancelDrain(a.ID)
		return nil, nil
	case protocol.MConfig:
		return c.Config(), nil
	case protocol.MSetConfig:
		a, err := decode[protocol.SetConfigParams](p)
		if err != nil {
			return nil, err
		}
		return nil, c.SetConfig(a.Config)
	case protocol.MOpenLog:
		a, err := decode[protocol.OpenLogParams](p)
		if err != nil {
			return nil, err
		}
		id, err := c.OpenLog(a.Ref, a.Options)
		if err == nil {
			cn.mu.Lock()
			cn.logs[id] = true
			cn.mu.Unlock()
			// The first status may have been published before registration.
			if st, err := c.LogStatus(id); err == nil {
				go cn.writeJSON(protocol.EventMessage{Event: api.Event{Type: api.EvLogStatus, LogStatus: &st}})
			}
		}
		return id, err
	case protocol.MLogLines:
		a, err := decode[protocol.LogLinesParams](p)
		if err != nil {
			return nil, err
		}
		return c.LogLines(a.ID, a.Offset, a.Limit)
	case protocol.MLoadFullLog:
		a, err := decode[protocol.LogIDParams](p)
		if err != nil {
			return nil, err
		}
		return nil, c.LoadFullLog(a.ID)
	case protocol.MSearchLog:
		a, err := decode[protocol.SearchLogParams](p)
		if err != nil {
			return nil, err
		}
		return c.SearchLog(a.ID, a.Search)
	case protocol.MDownloadLog:
		a, err := decode[protocol.DownloadLogParams](p)
		if err != nil {
			return nil, err
		}
		return nil, c.DownloadLog(ctx, a.Ref, a.Options, a.Path)
	case protocol.MCloseLog:
		a, err := decode[protocol.LogIDParams](p)
		if err != nil {
			return nil, err
		}
		cn.mu.Lock()
		delete(cn.logs, a.ID)
		cn.mu.Unlock()
		c.CloseLog(a.ID)
		return nil, nil
	case protocol.MStartExec:
		a, err := decode[protocol.StartExecParams](p)
		if err != nil {
			return nil, err
		}
		return cn.startExec(a)
	case protocol.MResizeExec:
		a, err := decode[protocol.ResizeExecParams](p)
		if err != nil {
			return nil, err
		}
		c.ExecResize(a.ID, a.Cols, a.Rows)
		return nil, nil
	case protocol.MCloseExec:
		a, err := decode[protocol.ExecIDParams](p)
		if err != nil {
			return nil, err
		}
		c.CloseExec(a.ID)
		return nil, nil
	case protocol.MStartPortForward:
		a, err := decode[protocol.StartPortForwardParams](p)
		if err != nil {
			return nil, err
		}
		return c.StartPortForward(a.Spec)
	case protocol.MStopPortForward:
		a, err := decode[protocol.PortForwardIDParams](p)
		if err != nil {
			return nil, err
		}
		c.StopPortForward(a.ID)
		return nil, nil
	case protocol.MPortForwards:
		return c.PortForwards(), nil
	case protocol.MSchema:
		a, err := decode[protocol.SchemaParams](p)
		if err != nil {
			return nil, err
		}
		return c.Schema(ctx, a.Context, a.GVR)
	case protocol.MDiagnostics:
		return cn.s.diagnostics(), nil
	case protocol.MPodMetrics, protocol.MSecretData, protocol.MOwnerChain, protocol.MUsedBy:
		a, err := decode[protocol.RefParams](p)
		if err != nil {
			return nil, err
		}
		switch req.Method {
		case protocol.MPodMetrics:
			return c.PodMetrics(ctx, a.Ref)
		case protocol.MSecretData:
			return c.SecretData(ctx, a.Ref)
		case protocol.MUsedBy:
			return c.UsedBy(ctx, a.Ref)
		}
		return c.OwnerChain(ctx, a.Ref)
	case protocol.MPodEnv:
		a, err := decode[protocol.PodEnvParams](p)
		if err != nil {
			return nil, err
		}
		return c.PodEnv(ctx, a.Ref, a.Container)
	case protocol.MSecretValue:
		a, err := decode[protocol.SecretValueParams](p)
		if err != nil {
			return nil, err
		}
		return c.SecretValue(ctx, a.Ref, a.Key)
	case protocol.MRunOverviewAction:
		a, err := decode[protocol.RunOverviewActionParams](p)
		if err != nil {
			return nil, err
		}
		return c.RunOverviewAction(ctx, a.Ref, a.Action, a.Confirm)
	case protocol.MFilterLog:
		a, err := decode[protocol.FilterLogParams](p)
		if err != nil {
			return nil, err
		}
		return c.FilterLog(a.ID, a.Search, a.Offset, a.Limit)
	case protocol.MSetLogSources:
		a, err := decode[protocol.SetLogSourcesParams](p)
		if err != nil {
			return nil, err
		}
		return nil, c.SetLogSources(a.ID, a.Sources)
	case protocol.MDeleteWithOptions:
		a, err := decode[protocol.DeleteWithOptionsParams](p)
		if err != nil {
			return nil, err
		}
		return nil, c.DeleteWithOptions(ctx, a.Ref, a.Options, a.Confirm)
	case protocol.MStartAttach:
		a, err := decode[protocol.StartAttachParams](p)
		if err != nil {
			return nil, err
		}
		return cn.startSession(func(out func([]byte)) (api.ExecID, error) {
			return c.StartAttach(a.Ref, a.Container, a.Cols, a.Rows, out)
		})
	case protocol.MRollbackReplicaSet:
		a, err := decode[protocol.ConfirmRefParams](p)
		if err != nil {
			return nil, err
		}
		return c.RollbackReplicaSet(ctx, a.Ref, a.Confirm)
	}
	return nil, &api.Error{Kind: api.ErrInvalid, Message: fmt.Sprintf("unknown method %q", req.Method)}
}

func (cn *conn) openView(spec api.ViewSpec) (api.ViewID, error) {
	id, err := cn.s.c.OpenView(spec)
	if err != nil {
		return "", err
	}
	cn.mu.Lock()
	cn.views[id] = true
	cn.mu.Unlock()
	// Events published between OpenView and registration were filtered; resend the current status.
	if st, err := cn.s.c.ViewStatus(id); err == nil {
		go cn.writeJSON(protocol.EventMessage{Event: api.Event{Type: api.EvViewStatus, ViewStatus: &st}})
	}
	return id, nil
}

func (cn *conn) startExec(a protocol.StartExecParams) (protocol.StartExecResult, error) {
	return cn.startSession(func(out func([]byte)) (api.ExecID, error) {
		return cn.s.c.StartExec(a.Ref, a.Container, a.Command, a.Cols, a.Rows, out)
	})
}

// startSession starts an exec or attach session whose output goes to a new binary channel.
func (cn *conn) startSession(start func(out func([]byte)) (api.ExecID, error)) (protocol.StartExecResult, error) {
	cn.mu.Lock()
	cn.nextChan++
	ch := cn.nextChan
	cn.mu.Unlock()
	id, err := start(func(b []byte) {
		cn.writeBinary(protocol.FrameExecOutput, ch, b)
	})
	if err != nil {
		return protocol.StartExecResult{}, err
	}
	cn.mu.Lock()
	cn.execs[id] = ch
	cn.channels[ch] = id
	cn.mu.Unlock()
	return protocol.StartExecResult{ID: id, Channel: ch}, nil
}
