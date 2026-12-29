package server

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

const (
	// wsReadLimit bounds each client message because this endpoint only consumes small control frames.
	wsReadLimit = 32 << 10
	// wsWriteTimeout bounds event writes so a slow client cannot hold a user-data request open.
	wsWriteTimeout = 5 * time.Second
	// wsShutdownTimeout bounds the server-shutdown notification phase.
	wsShutdownTimeout = 3 * time.Second
)

// wsShutdownFrame is the final text notification sent before server shutdown.
var wsShutdownFrame = []byte(`{"MessageType":"ServerShuttingDown","Data":""}`)

// wsMessage is the outer envelope used by Emby WebSocket notifications.
type wsMessage struct {
	MessageType string `json:"MessageType"`
	Data        any    `json:"Data"`
}

// wsUserDataChanged contains one user's updated item data.
type wsUserDataChanged struct {
	UserID       string  `json:"UserId"`
	UserDataList []gin.H `json:"UserDataList"`
}

// wsClient represents one authenticated, user-scoped WebSocket connection.
type wsClient struct {
	conn    *websocket.Conn
	userID  int64
	token   string
	writeMu sync.Mutex
}

// write serializes outbound frames for this client.
//
// ctx bounds the write lifetime, messageType selects the WebSocket frame type, and data is the frame body.
// The method returns the write error, if any.
func (c *wsClient) write(ctx context.Context, messageType websocket.MessageType, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.conn.Write(ctx, messageType, data)
}

// wsHub tracks authenticated connections by user and coordinates shutdown.
type wsHub struct {
	mu           sync.Mutex
	clients      map[int64]map[*wsClient]struct{}
	shuttingDown bool
}

// newWSHub creates an empty WebSocket connection registry.
//
// It returns a hub ready to accept authenticated clients.
func newWSHub() *wsHub {
	return &wsHub{clients: make(map[int64]map[*wsClient]struct{})}
}

// add registers c for its authenticated user unless shutdown has started.
//
// c is the connected client. The method returns false once the hub has started shutdown.
func (h *wsHub) add(c *wsClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shuttingDown {
		return false
	}
	set := h.clients[c.userID]
	if set == nil {
		set = make(map[*wsClient]struct{})
		h.clients[c.userID] = set
	}
	set[c] = struct{}{}
	return true
}

// remove unregisters c from its user's connection set.
//
// c is the client to remove. The method has no return value.
func (h *wsHub) remove(c *wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.clients[c.userID]
	delete(set, c)
	if len(set) == 0 {
		delete(h.clients, c.userID)
	}
}

// subscribers returns a snapshot of the active clients for userID.
//
// userID is the account whose UserData changed. The returned slice is empty after shutdown begins.
func (h *wsHub) subscribers(userID int64) []*wsClient {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shuttingDown {
		return nil
	}
	set := h.clients[userID]
	out := make([]*wsClient, 0, len(set))
	for client := range set {
		out = append(out, client)
	}
	return out
}

// shutdown stops accepting clients and sends a bounded shutdown event to current clients.
//
// The method has no parameters or return value. It is safe to call more than once.
func (h *wsHub) shutdown() {
	h.mu.Lock()
	if h.shuttingDown {
		h.mu.Unlock()
		return
	}
	h.shuttingDown = true
	var clients []*wsClient
	for _, set := range h.clients {
		for client := range set {
			clients = append(clients, client)
		}
	}
	h.clients = nil
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), wsShutdownTimeout)
	defer cancel()
	for _, client := range clients {
		_ = client.write(ctx, websocket.MessageText, wsShutdownFrame)
		_ = client.conn.CloseNow()
	}
}

// embyWebSocket upgrades an authenticated request to the Emby notification channel.
//
// c contains the request authentication context. The handler writes the WebSocket handshake and then reads control frames until the client disconnects or the app shuts down.
func (a *App) embyWebSocket(c *gin.Context) {
	conn, err := websocket.Accept(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	client := &wsClient{conn: conn, userID: a.db.UserID(), token: requestToken(c)}
	if a.ws == nil || !a.ws.add(client) {
		_ = conn.CloseNow()
		return
	}
	defer func() {
		a.ws.remove(client)
		_ = conn.CloseNow()
	}()

	conn.SetReadLimit(wsReadLimit)
	for {
		if _, _, err := conn.Read(a.rootCtx); err != nil {
			return
		}
	}
}

// notifyUserDataChanged sends the updated item data only to connections for userID.
//
// userID is the owning account and userData is the post-write Emby DTO. Invalid credentials and failed client writes close the affected connection.
func (a *App) notifyUserDataChanged(userID int64, userData gin.H) {
	if a.ws == nil {
		return
	}
	payload, err := json.Marshal(wsMessage{
		MessageType: "UserDataChanged",
		Data: wsUserDataChanged{
			UserID:       strconv.FormatInt(userID, 10),
			UserDataList: []gin.H{userData},
		},
	})
	if err != nil {
		return
	}
	for _, client := range a.ws.subscribers(userID) {
		if !a.wsCredentialValid(client) {
			a.ws.remove(client)
			_ = client.conn.CloseNow()
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), wsWriteTimeout)
		err := client.write(ctx, websocket.MessageText, payload)
		cancel()
		if err != nil {
			a.ws.remove(client)
			_ = client.conn.CloseNow()
		}
	}
}

// wsCredentialValid checks that a client's token still resolves to its original enabled account.
//
// client is an authenticated connection. The method returns false for revoked, expired, disabled, or mismatched credentials.
// Token and API-key lookups use Store.AuthenticateCredential's process-local cache: revocation and
// disablement bump the store credential revision and invalidate cached entries immediately, so broadcasts
// avoid per-socket SQL queries without delaying credential revocation.
func (a *App) wsCredentialValid(client *wsClient) bool {
	if client.token == "" {
		return false
	}
	user, ok, err := a.db.AuthenticateCredential(client.token)
	if err != nil || !ok || user.Disabled {
		return false
	}
	return user.ID == client.userID
}
