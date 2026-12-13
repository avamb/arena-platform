package hscannerapp

// ws.go — the hint socket of the door-control app (spec 69 section 5.3,
// MA-16). The socket only goes DOWN and only says "ask the changes of this
// date": {"type":"changes","session_id":"..."}. It never carries a guest
// name, a code or any ticket data; the phone reads them from
// GET .../changes by cursor.
//
//   - POST /v1/scanner-app/ws-ticket (device token, scan.perform, active
//     device) issues a one-time ticket, 30 seconds;
//   - GET /v1/scanner-app/ws?ticket=... takes the ticket (deleted on use)
//     and upgrades. A malformed, unknown, used or expired ticket, or a
//     device revoked since, is 401 before the upgrade; a device of a closed
//     pass is 403.
//
// GET /ws is limited per address in the database (scannerapp.CheckSocketLimit,
// 429 scanner_app.too_many_socket_attempts).
//
// While open, the socket re-reads its device and its dates when the device
// or its pass changes (a notification) and every socketRecheckEvery anyway:
// a revoked device gets {"type":"revoked"} and the socket closes (4401), a
// closed pass gets {"type":"pass_closed"} (4403), a date the device no
// longer sees is no longer hinted (checked right before every send), and a
// re-check that fails on the database closes the socket (1013). A ping message goes every socketPingEvery;
// a protocol ping that is not answered closes the socket. Anything the phone
// sends closes it (1008): the channel is one-way.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/platform/auth"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/httpserver/httputil"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/scannerapp"
)

const (
	socketPingEvery    = 25 * time.Second
	socketRecheckEvery = 15 * time.Second
	socketWriteTimeout = 10 * time.Second
	socketPongTimeout  = 10 * time.Second
	// socketRetryAfter is the Retry-After of a refused connect, in seconds.
	socketRetryAfter = 60
	// socketReadLimit bounds a frame the phone may send; it may send none
	// but the control frames.
	socketReadLimit = 512
)

// Close codes of the hint socket.
const (
	SocketCloseRevoked    websocket.StatusCode = 4401
	SocketClosePassClosed websocket.StatusCode = 4403
	SocketCloseReplaced   websocket.StatusCode = 4409
)

// Message types of the hint socket.
const (
	SocketMsgChanges    = "changes"
	SocketMsgRevoked    = "revoked"
	SocketMsgPassClosed = "pass_closed"
	SocketMsgPing       = "ping"
)

// SocketMessage is one message of the hint socket.
type SocketMessage struct {
	Type      string     `json:"type"`
	SessionID *uuid.UUID `json:"session_id,omitempty"`
}

// WSTicketBody is the 200 body of POST /v1/scanner-app/ws-ticket.
type WSTicketBody struct {
	Ticket           string    `json:"ticket"`
	ExpiresAt        time.Time `json:"expires_at"`
	ExpiresInSeconds int       `json:"expires_in_seconds"`
}

// HandleWSTicket is POST /v1/scanner-app/ws-ticket.
func (h *Handler) HandleWSTicket(w http.ResponseWriter, r *http.Request) {
	d, ok := scannerapp.DeviceFromContext(r.Context())
	if !ok {
		writeUnauthorized(w, r)
		return
	}
	if h.Pool == nil {
		writeNoDB(w, r)
		return
	}
	if h.Hub == nil {
		writeErr(w, r, http.StatusServiceUnavailable, "scanner_app.socket_unavailable", "the hint socket is not available")
		return
	}
	now := h.now()
	raw, expires, err := scannerapp.IssueWSTicket(r.Context(), h.Pool, d, now)
	if errors.Is(err, scannerapp.ErrTooManyWSTickets) {
		w.Header().Set("Retry-After", strconv.Itoa(int(scannerapp.WSTicketTTL/time.Second)))
		writeErr(w, r, http.StatusTooManyRequests, "scanner_app.too_many_ws_tickets",
			"too many unused socket tickets; use one or wait until they expire")
		return
	}
	if err != nil {
		h.Logger.Error("hscannerapp: issue socket ticket failed", "error", err.Error())
		writeErr(w, r, http.StatusInternalServerError, "scanner_app.ws_ticket_failed", "the socket ticket could not be issued")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httputil.WriteJSON(w, http.StatusOK, WSTicketBody{
		Ticket: raw, ExpiresAt: expires, ExpiresInSeconds: int(scannerapp.WSTicketTTL / time.Second),
	})
}

// HandleWS is GET /v1/scanner-app/ws?ticket=...
func (h *Handler) HandleWS(w http.ResponseWriter, r *http.Request) {
	if h.Pool == nil {
		writeNoDB(w, r)
		return
	}
	if h.Hub == nil {
		writeErr(w, r, http.StatusServiceUnavailable, "scanner_app.socket_unavailable", "the hint socket is not available")
		return
	}
	log := h.Logger
	now := h.now()
	// The connect limit of the address, as the pairing limit: counted in the
	// database, checked before the ticket is looked at.
	ipHash := scannerapp.HashIP(httputil.TrustedClientIP(r, h.TrustedProxies))
	if err := scannerapp.CheckSocketLimit(r.Context(), h.Pool, ipHash, now); err != nil {
		if errors.Is(err, scannerapp.ErrTooManySocketAttempts) {
			w.Header().Set("Retry-After", strconv.Itoa(socketRetryAfter))
			writeErr(w, r, http.StatusTooManyRequests, "scanner_app.too_many_socket_attempts",
				"too many socket connects from this address; wait and try again")
			return
		}
		log.Error("hscannerapp: socket connect limit check failed", "error", err.Error())
		writeErr(w, r, http.StatusInternalServerError, "scanner_app.socket_failed", "the socket could not be opened")
		return
	}
	d, err := scannerapp.TakeWSTicket(r.Context(), h.Pool, r.URL.Query().Get("ticket"), now)
	if err == nil || isSocketRejection(err) {
		if rerr := scannerapp.RecordSocketAttempt(r.Context(), h.Pool, ipHash, err != nil, now); rerr != nil {
			log.Warn("hscannerapp: socket connect not recorded", "error", rerr.Error())
		}
	}
	if err != nil {
		if isSocketRejection(err) {
			log.Warn("hscannerapp: socket refused", "reason", err.Error())
			w.Header().Set(auth.HeaderWWWAuthenticate, auth.WWWAuthenticateBearer)
			writeErr(w, r, http.StatusUnauthorized, "auth.invalid_token", "the socket ticket is not valid")
			return
		}
		log.Error("hscannerapp: socket ticket check failed", "error", err.Error())
		writeErr(w, r, http.StatusInternalServerError, "scanner_app.socket_failed", "the socket could not be opened")
		return
	}
	if d.State == scannerapp.StateUploadOnly {
		writeErr(w, r, http.StatusForbidden, "scanner_app.pass_closed",
			"the pass is closed; the device may only upload the scans it kept")
		return
	}
	sessions, err := scannerapp.SocketSessions(r.Context(), h.Pool, d, now)
	if err != nil {
		log.Error("hscannerapp: socket sessions failed", "error", err.Error())
		writeErr(w, r, http.StatusInternalServerError, "scanner_app.socket_failed", "the socket could not be opened")
		return
	}
	sock, err := h.Hub.Register(r.Context(), d)
	if err != nil {
		writeErr(w, r, http.StatusServiceUnavailable, "scanner_app.socket_unavailable", "the hint socket is not available")
		return
	}
	defer h.Hub.Unregister(sock)
	h.Hub.SetSessions(sock, sessions)

	// The server's read and write timeouts are set on the connection before
	// the handler runs. net/http clears them on hijack today; clear them here
	// too, so the socket does not depend on it
	// (TestScannerAppMA16_SocketOutlivesServerTimeouts).
	rc := http.NewResponseController(w)
	if err := errors.Join(rc.SetReadDeadline(time.Time{}), rc.SetWriteDeadline(time.Time{})); err != nil {
		log.Warn("hscannerapp: socket deadlines not cleared", "error", err.Error())
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		log.Warn("hscannerapp: socket upgrade failed", "error", err.Error())
		return
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(socketReadLimit)
	// The request context ends with the request timeout; the socket lives on.
	ctx := c.CloseRead(context.WithoutCancel(r.Context()))
	h.serveSocket(ctx, c, sock, log)
}

// isSocketRejection reports whether err refuses the ticket or its device
// (401), not an infrastructure failure.
func isSocketRejection(err error) bool {
	return errors.Is(err, scannerapp.ErrWSTicketInvalid) ||
		errors.Is(err, scannerapp.ErrUnknown) ||
		errors.Is(err, scannerapp.ErrRevoked) ||
		errors.Is(err, scannerapp.ErrAccessEnded)
}

func (h *Handler) serveSocket(ctx context.Context, c *websocket.Conn, sock *scannerapp.Socket, log *slog.Logger) {
	ping := time.NewTicker(socketPingEvery)
	defer ping.Stop()
	recheck := time.NewTicker(socketRecheckEvery)
	defer recheck.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sock.Wake():
			ev := sock.Take()
			switch ev.Close {
			case scannerapp.CloseReplaced:
				_ = c.Close(SocketCloseReplaced, "replaced by a newer socket of the device")
				return
			case scannerapp.CloseShutdown:
				_ = c.Close(websocket.StatusGoingAway, "server stopping")
				return
			}
			if ev.Recheck && !h.recheckSocket(ctx, c, sock, log) {
				return
			}
			for _, id := range ev.Sessions {
				// Right before every send: the device may have lost the date
				// since the hint was queued.
				if !h.Hub.Subscribed(sock, id) {
					continue
				}
				if writeSocket(ctx, c, SocketMessage{Type: SocketMsgChanges, SessionID: &id}) != nil {
					return
				}
			}
		case <-recheck.C:
			if !h.recheckSocket(ctx, c, sock, log) {
				return
			}
		case <-ping.C:
			if writeSocket(ctx, c, SocketMessage{Type: SocketMsgPing}) != nil {
				return
			}
			pctx, cancel := context.WithTimeout(ctx, socketPongTimeout)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// recheckSocket reads the device and its dates again. false: the socket was
// closed (revoked, pass closed or a dead connection).
func (h *Handler) recheckSocket(ctx context.Context, c *websocket.Conn, sock *scannerapp.Socket, log *slog.Logger) bool {
	now := h.now()
	d, err := scannerapp.DeviceByID(ctx, h.Pool, sock.DeviceID, now)
	switch {
	case err != nil && isSocketRejection(err):
		if writeSocket(ctx, c, SocketMessage{Type: SocketMsgRevoked}) == nil {
			_ = c.Close(SocketCloseRevoked, "device revoked")
		}
		return false
	case err != nil:
		// Fail closed: a socket whose right cannot be checked is not kept on
		// old subscriptions. The phone reconnects and asks by cursor.
		if ctx.Err() == nil {
			log.Warn("hscannerapp: socket re-check failed, closed", "device_id", sock.DeviceID.String(), "error", err.Error())
			_ = c.Close(websocket.StatusTryAgainLater, "re-check failed")
		}
		return false
	case d.State == scannerapp.StateUploadOnly:
		if writeSocket(ctx, c, SocketMessage{Type: SocketMsgPassClosed}) == nil {
			_ = c.Close(SocketClosePassClosed, "pass closed")
		}
		return false
	}
	ids, err := scannerapp.SocketSessions(ctx, h.Pool, d, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("hscannerapp: socket sessions re-read failed, closed", "device_id", sock.DeviceID.String(), "error", err.Error())
			_ = c.Close(websocket.StatusTryAgainLater, "re-check failed")
		}
		return false
	}
	h.Hub.SetSessions(sock, ids)
	return true
}

func writeSocket(ctx context.Context, c *websocket.Conn, m SocketMessage) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, socketWriteTimeout)
	defer cancel()
	return c.Write(wctx, websocket.MessageText, b)
}
