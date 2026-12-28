package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"emby-go/internal/store"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
)

// wsTestURL builds a WebSocket URL for a path and query on ts.
//
// ts is the HTTP test server, path is the endpoint path, and query is the raw query string. The function returns the corresponding ws URL.
func wsTestURL(ts *httptest.Server, path, query string) string {
	u, err := url.Parse(ts.URL)
	if err != nil {
		panic(err)
	}
	u.Scheme = "ws"
	u.Path = path
	u.RawQuery = query
	return u.String()
}

// wsTestDial connects to one Emby WebSocket endpoint and registers cleanup.
//
// t owns the test, ts is the HTTP test server, path is the endpoint path, query is the raw query string, and header contains optional authentication headers. The function returns the connected WebSocket client or fails the test.
func wsTestDial(t *testing.T, ts *httptest.Server, path, query string, header http.Header) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var options *websocket.DialOptions
	if header != nil {
		options = &websocket.DialOptions{HTTPHeader: header}
	}
	conn, response, err := websocket.Dial(ctx, wsTestURL(ts, path, query), options)
	if response != nil && response.Body != nil {
		response.Body.Close()
	}
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("dial %s failed with status %d: %v", path, status, err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

// wsTestRead reads one text frame before the timeout.
//
// t owns the test, conn is the client connection, and timeout bounds the read. The function returns the frame text or fails the test.
func wsTestRead(t *testing.T, conn *websocket.Conn, timeout time.Duration) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read WebSocket frame: %v", err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("WebSocket frame type=%v want text", typ)
	}
	return data
}

// wsTestExpectNoFrame confirms that conn remains quiet for the timeout window.
//
// t owns the test, conn is the client connection, and timeout is the observation interval. The function fails if a frame arrives or the connection closes.
func wsTestExpectNoFrame(t *testing.T, conn *websocket.Conn, timeout time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err == nil {
		t.Fatalf("unexpected WebSocket frame: %s", data)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WebSocket closed during idle window: %v", err)
	}
}

// wsTestFirstMovieID gets the first media item ID from ts.
//
// t owns the test, ts is the HTTP test server, and token authenticates the request. The function returns the first item ID or fails the test.
func wsTestFirstMovieID(t *testing.T, ts *httptest.Server, token string) string {
	t.Helper()
	response, body := embyRaw(t, ts, http.MethodGet, "/Items?Limit=1", token, "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /Items status=%d body=%s", response.StatusCode, body)
	}
	var result struct {
		Items []struct {
			ID string `json:"Id"`
		} `json:"Items"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode /Items: %v body=%s", err, body)
	}
	if len(result.Items) == 0 || result.Items[0].ID == "" {
		t.Fatalf("/Items returned no media IDs: %s", body)
	}
	return result.Items[0].ID
}

// wsTestViewer creates a viewer account, grants library access, and stores token.
//
// t owns the test, a is the running application, and token is a test-only credential. The function returns the account.
func wsTestViewer(t *testing.T, a *App, token string) store.User {
	t.Helper()
	user, err := a.db.CreateUser("ws-viewer", "websocket-pass-123")
	if err != nil {
		t.Fatal(err)
	}
	libraries, err := a.db.Libraries()
	if err != nil || len(libraries) == 0 {
		t.Fatalf("list libraries: count=%d err=%v", len(libraries), err)
	}
	if err := a.db.ForUser(user.ID).SaveLibraryAccessPolicy(store.LibraryAccessPolicy{LibraryIDs: []int64{libraries[0].ID}}); err != nil {
		t.Fatal(err)
	}
	if err := a.db.SaveUserToken(token, user.ID); err != nil {
		t.Fatal(err)
	}
	return user
}

// wsTestWaitClients waits until the connection registry contains want clients.
//
// t owns the test, a is the running application, and want is the expected total client count. The function fails if the count does not settle before its deadline.
func wsTestWaitClients(t *testing.T, a *App, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		a.ws.mu.Lock()
		got := 0
		for _, clients := range a.ws.clients {
			got += len(clients)
		}
		a.ws.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("WebSocket client count=%d want=%d", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// wsTestUserDataFrame validates an Emby UserDataChanged frame and returns its owning user ID.
//
// t owns the test and data is the WebSocket frame text. The function returns the user ID and first UserData item.
func wsTestUserDataFrame(t *testing.T, data []byte) (string, map[string]any) {
	t.Helper()
	var message struct {
		MessageType string `json:"MessageType"`
		Data        struct {
			UserID       string           `json:"UserId"`
			UserDataList []map[string]any `json:"UserDataList"`
		} `json:"Data"`
	}
	if err := json.Unmarshal(data, &message); err != nil {
		t.Fatalf("decode UserDataChanged: %v body=%s", err, data)
	}
	if message.MessageType != "UserDataChanged" || len(message.Data.UserDataList) != 1 {
		t.Fatalf("unexpected WebSocket envelope: %s", data)
	}
	return message.Data.UserID, message.Data.UserDataList[0]
}

// TestEmbyWebSocketHandshakeAndAuthentication covers both supported paths and auth methods.
//
// t owns the test and all test server resources.
func TestEmbyWebSocketHandshakeAndAuthentication(t *testing.T) {
	_, ts, token := contractEnv(t)
	query := "api_key=" + url.QueryEscape(token)
	for _, path := range []string{"/embywebsocket", "/emby/embywebsocket"} {
		conn := wsTestDial(t, ts, path, query, nil)
		if err := conn.Close(websocket.StatusNormalClosure, "done"); err != nil {
			t.Fatalf("close %s: %v", path, err)
		}
	}
	headerConn := wsTestDial(t, ts, "/embywebsocket", "", http.Header{"X-Emby-Token": []string{token}})
	if err := headerConn.Close(websocket.StatusNormalClosure, "done"); err != nil {
		t.Fatalf("close header-authenticated connection: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, response, err := websocket.Dial(ctx, wsTestURL(ts, "/embywebsocket", ""), nil)
	if conn != nil {
		_ = conn.CloseNow()
	}
	if response != nil && response.Body != nil {
		response.Body.Close()
	}
	if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("anonymous WebSocket status=%d err=%v", status, err)
	}
}

// TestEmbyWebSocketUserDataIsolationAndNoOpWrites checks user scoping and avoids duplicate events.
//
// t owns the test and all test server resources.
func TestEmbyWebSocketUserDataIsolationAndNoOpWrites(t *testing.T) {
	app, ts, adminToken := contractEnv(t)
	movieID := wsTestFirstMovieID(t, ts, adminToken)
	viewerToken := "ws-viewer-token"
	viewer := wsTestViewer(t, app, viewerToken)
	adminConn := wsTestDial(t, ts, "/embywebsocket", "api_key="+url.QueryEscape(adminToken), nil)
	viewerConn := wsTestDial(t, ts, "/emby/embywebsocket", "api_key="+url.QueryEscape(viewerToken), nil)
	wsTestWaitClients(t, app, 2)

	response, body := embyRaw(t, ts, http.MethodPost, "/Users/1/FavoriteItems/"+movieID, adminToken, "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("favorite status=%d body=%s", response.StatusCode, body)
	}
	userID, data := wsTestUserDataFrame(t, wsTestRead(t, adminConn, 3*time.Second))
	if userID != "1" || data["ItemId"] != movieID || data["IsFavorite"] != true {
		t.Fatalf("unexpected admin UserDataChanged user=%s data=%v", userID, data)
	}
	wsTestExpectNoFrame(t, viewerConn, 100*time.Millisecond)
	_ = viewerConn.CloseNow()
	wsTestWaitClients(t, app, 1)
	viewerConn = wsTestDial(t, ts, "/emby/embywebsocket", "api_key="+url.QueryEscape(viewerToken), nil)
	wsTestWaitClients(t, app, 2)

	response, body = embyRaw(t, ts, http.MethodPost, "/Users/1/FavoriteItems/"+movieID, adminToken, "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("repeat favorite status=%d body=%s", response.StatusCode, body)
	}
	wsTestExpectNoFrame(t, adminConn, 100*time.Millisecond)
	_ = adminConn.CloseNow()
	wsTestWaitClients(t, app, 1)
	adminConn = wsTestDial(t, ts, "/embywebsocket", "api_key="+url.QueryEscape(adminToken), nil)
	wsTestWaitClients(t, app, 2)

	viewerPath := "/Users/" + strconv.FormatInt(viewer.ID, 10) + "/FavoriteItems/" + movieID
	response, body = embyRaw(t, ts, http.MethodPost, viewerPath, viewerToken, "")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("viewer favorite status=%d body=%s", response.StatusCode, body)
	}
	userID, data = wsTestUserDataFrame(t, wsTestRead(t, viewerConn, 3*time.Second))
	if userID != strconv.FormatInt(viewer.ID, 10) || data["ItemId"] != movieID || data["IsFavorite"] != true {
		t.Fatalf("unexpected viewer UserDataChanged user=%s data=%v", userID, data)
	}
	wsTestExpectNoFrame(t, adminConn, 100*time.Millisecond)
}

// TestEmbyWebSocketRevocationAndShutdown covers credential revalidation and the shutdown frame.
//
// t owns the test and all test server resources.
func TestEmbyWebSocketRevocationAndShutdown(t *testing.T) {
	app, ts, token := contractEnv(t)
	conn := wsTestDial(t, ts, "/embywebsocket", "api_key="+url.QueryEscape(token), nil)
	wsTestWaitClients(t, app, 1)
	if err := app.db.DeleteAccessToken(token); err != nil {
		t.Fatal(err)
	}
	app.notifyUserDataChanged(1, gin.H{"Key": "1"})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("revoked WebSocket received a frame")
	}

	shutdownApp, shutdownTS, shutdownToken := contractEnv(t)
	conn = wsTestDial(t, shutdownTS, "/embywebsocket", "api_key="+url.QueryEscape(shutdownToken), nil)
	wsTestWaitClients(t, shutdownApp, 1)
	shutdownApp.ws.shutdown()
	var message wsMessage
	if err := json.Unmarshal(wsTestRead(t, conn, 3*time.Second), &message); err != nil {
		t.Fatal(err)
	}
	if message.MessageType != "ServerShuttingDown" {
		t.Fatalf("shutdown MessageType=%q", message.MessageType)
	}
}
