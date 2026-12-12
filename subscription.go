package graphql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/google/uuid"
)

// SubscriptionProtocolType represents the protocol specification enum of the subscription.
type SubscriptionProtocolType string

// internal subscription status.
type SubscriptionStatus int32

const (
	// internal state machine status.
	scStatusRunning int32 = 1
	scStatusClosing int32 = 2

	// SubscriptionWaiting the subscription hasn't been registered to the server.
	SubscriptionWaiting SubscriptionStatus = 0
	// SubscriptionRunning the subscription is up and running.
	SubscriptionRunning SubscriptionStatus = 1
	// SubscriptionUnsubscribed the subscription was manually unsubscribed by the user.
	SubscriptionUnsubscribed SubscriptionStatus = 2

	// SubscriptionsTransportWS the enum implements the subscription transport that follows Apollo's subscriptions-transport-ws protocol specification
	// https://github.com/apollographql/subscriptions-transport-ws/blob/master/PROTOCOL.md
	SubscriptionsTransportWS SubscriptionProtocolType = "subscriptions-transport-ws"

	// GraphQLWS enum implements GraphQL over WebSocket Protocol (graphql-ws)
	// https://github.com/enisdenjo/graphql-ws/blob/master/PROTOCOL.md
	GraphQLWS SubscriptionProtocolType = "graphql-ws"

	// Receiving a message of a type or format which is not specified in this document
	// The <error-message> can be vaguely descriptive on why the received message is invalid.
	StatusInvalidMessage websocket.StatusCode = 4400
	// if the connection is not acknowledged, the socket will be closed immediately with the event 4401: Unauthorized.
	StatusUnauthorized websocket.StatusCode = 4401
	// if the connection is unauthorized and be rejected by the server.
	StatusForbidden websocket.StatusCode = 4403
	// Connection initialisation timeout.
	StatusConnectionInitialisationTimeout websocket.StatusCode = 4408
	// Subscriber for <generated-id> already exists.
	StatusSubscriberAlreadyExists websocket.StatusCode = 4409
	// Too many initialisation requests.
	StatusTooManyInitialisationRequests websocket.StatusCode = 4429
)

// OperationMessageType represents a subscription message enum type.
type OperationMessageType string

const (
	// Unknown operation type, for logging only.
	GQLUnknown OperationMessageType = "unknown"
	// Internal status, for logging only.
	GQLInternal OperationMessageType = "internal"

	// @deprecated: use GQLUnknown instead.
	GQL_UNKNOWN = GQLUnknown
	// @deprecated: use GQLInternal instead.
	GQL_INTERNAL = GQLInternal
)

var (
	// ErrSubscriptionStopped a special error which forces the subscription stop.
	ErrSubscriptionStopped = errors.New("subscription stopped")
	// ErrSubscriptionNotExists an error denoting that subscription does not exist.
	ErrSubscriptionNotExists = errors.New("subscription does not exist")
	// ErrWebsocketConnectionIdleTimeout indicates that the websocket connection has not received any new messages for a long interval.
	ErrWebsocketConnectionIdleTimeout = errors.New("websocket connection idle timeout")
	// errRestartSubscriptionClient an error to ask the subscription client to restart.
	errRestartSubscriptionClient = errors.New("restart subscription client")
	// Keep the timeout cause even if our close handshake succeeds with status 1000.
	errWebsocketReadTimeout = fmt.Errorf("websocket read: %w", context.DeadlineExceeded)
)

// OperationMessage represents a subscription operation message.
type OperationMessage struct {
	ID      string               `json:"id,omitempty"`
	Type    OperationMessageType `json:"type"`
	Payload json.RawMessage      `json:"payload,omitempty"`
}

// String overrides the default Stringer to return json string for debugging.
func (om OperationMessage) String() string {
	bs, _ := json.Marshal(om) //nolint:errchkjson

	return string(bs)
}

// WebsocketHandler abstracts WebSocket connection functions
// ReadJSON and WriteJSON data of a frame from the WebSocket connection.
// Close the WebSocket connection.
type WebsocketConn interface {
	ReadJSON(v any) error
	WriteJSON(v any) error
	Ping() error
	Close() error
	// SetReadLimit sets the maximum size in bytes for a message read from the peer. If a
	// message exceeds the limit, the connection sends a close message to the peer
	// and returns ErrReadLimit to the application.
	SetReadLimit(limit int64)
	// GetCloseStatus tries to get WebSocket close status from error
	// return -1 if the error is unknown
	// https://www.iana.org/assignments/websocket/websocket.xhtml
	GetCloseStatus(err error) int32
}

// SubscriptionProtocol abstracts the life-cycle of subscription protocol implementation for a specific transport protocol.
type SubscriptionProtocol interface {
	// GetSubprotocols returns subprotocol names of the subscription transport
	// The graphql server depends on the Sec-WebSocket-Protocol header to return the correct message specification
	GetSubprotocols() []string
	// ConnectionInit sends a initial request to establish a connection within the existing socket
	ConnectionInit(ctx *SubscriptionContext, connectionParams map[string]any) error
	// Subscribe requests an graphql operation specified in the payload message
	Subscribe(ctx *SubscriptionContext, sub Subscription) error
	// Unsubscribe sends a request to stop listening and complete the subscription
	Unsubscribe(ctx *SubscriptionContext, sub Subscription) error
	// OnMessage listens ongoing messages from server
	OnMessage(ctx *SubscriptionContext, subscription Subscription, message OperationMessage) error
	// Close terminates all subscriptions of the current websocket
	Close(ctx *SubscriptionContext) error
}

// SubscriptionContext represents a shared context for protocol implementations with the websocket connection inside.
type SubscriptionContext struct {
	context.Context

	client *SubscriptionClient
	// The unique id across the session life-cycle.
	sessionID     uuid.UUID
	websocketConn WebsocketConn

	connectionInitAt      time.Time
	lastReceivedMessageAt time.Time
	acknowledged          bool
	closed                bool
	cancel                context.CancelFunc
	subscriptions         map[string]Subscription
	mutex                 sync.Mutex
}

// Log prints condition logging with message type filters.
func (sc *SubscriptionContext) Log(
	message any,
	metadata map[string]any,
	opType OperationMessageType,
) {
	metadata["session_id"] = sc.sessionID
	if conn, ok := sc.websocketConn.(*WebsocketHandler); ok {
		metadata["connection_id"] = conn.GetID()
	}

	sc.client.printLog(message, metadata, opType)
}

// OnConnectionAlive executes the OnConnectionAlive callback if exists.
func (sc *SubscriptionContext) OnConnectionAlive() {
	if sc.client != nil && sc.client.onConnectionAlive != nil {
		sc.client.onConnectionAlive()
	}
}

// OnConnected executes the OnConnected callback if exists.
func (sc *SubscriptionContext) OnConnected() {
	if sc.client != nil && sc.client.onConnected != nil {
		sc.client.onConnected()
	}
}

// OnDisconnected executes the OnDisconnected callback if exists.
func (sc *SubscriptionContext) OnDisconnected() {
	if sc.client != nil && sc.client.onDisconnected != nil {
		sc.client.onDisconnected()
	}
}

// OnSubscriptionComplete executes the OnSubscriptionComplete callback if exists.
func (sc *SubscriptionContext) OnSubscriptionComplete(subscription Subscription) {
	if sc.client != nil && sc.client.onSubscriptionComplete != nil {
		sc.client.onSubscriptionComplete(subscription)
	}
}

// SetCancel set the cancel function of the inner context.
func (sc *SubscriptionContext) Cancel() {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	if sc.cancel != nil {
		sc.cancel()
		sc.cancel = nil
	}
}

// GetWebsocketConn get the current websocket connection.
func (sc *SubscriptionContext) GetWebsocketConn() WebsocketConn {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	return sc.websocketConn
}

// SetWebsocketConn set the current websocket connection.
func (sc *SubscriptionContext) SetWebsocketConn(conn WebsocketConn) {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	sc.websocketConn = conn
}

func (sc *SubscriptionContext) getConnectionInitAt() time.Time {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	return sc.connectionInitAt
}

func (sc *SubscriptionContext) setLastReceivedMessageAt(t time.Time) {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	sc.lastReceivedMessageAt = t
}

func (sc *SubscriptionContext) getLastReceivedMessageAt() time.Time {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	return sc.lastReceivedMessageAt
}

// GetSubscription get the subscription state by id.
func (sc *SubscriptionContext) GetSubscription(id string) *Subscription {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	if sc.subscriptions == nil {
		return nil
	}

	sub, found := sc.subscriptions[id]
	if found {
		return &sub
	}

	for _, s := range sc.subscriptions {
		if id == s.id {
			return &s
		}
	}

	return nil
}

// GetSubscriptionsLength returns the length of subscriptions by status.
func (sc *SubscriptionContext) GetSubscriptionsLength(status []SubscriptionStatus) int {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	if len(status) == 0 {
		return len(sc.subscriptions)
	}

	count := 0

	for _, sub := range sc.subscriptions {
		if slices.Contains(status, sub.status) {
			count++
		}
	}

	return count
}

// GetSubscription get all available subscriptions in the context.
func (sc *SubscriptionContext) GetSubscriptions() map[string]Subscription {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	newMap := make(map[string]Subscription)
	maps.Copy(newMap, sc.subscriptions)

	return newMap
}

// if subscription is nil, removes the subscription from the map.
func (sc *SubscriptionContext) SetSubscription(key string, sub *Subscription) {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	if sub == nil {
		delete(sc.subscriptions, key)
	} else {
		sc.subscriptions[key] = *sub
	}
}

// GetAcknowledge get the acknowledge status.
func (sc *SubscriptionContext) GetAcknowledge() bool {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	return sc.acknowledged
}

// SetAcknowledge set the acknowledge status.
func (sc *SubscriptionContext) SetAcknowledge(value bool) {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	sc.acknowledged = value
}

// IsClosed get the closed status.
func (sc *SubscriptionContext) IsClosed() bool {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	return sc.closed
}

// SetAcknowledge set the acknowledge status.
func (sc *SubscriptionContext) SetClosed(value bool) {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	sc.closed = value
}

// Close closes the context and the inner websocket connection if exists.
func (sc *SubscriptionContext) Close() error {
	sc.mutex.Lock()
	if sc.closed {
		sc.mutex.Unlock()

		return nil
	}
	sc.closed = true
	conn := sc.websocketConn
	sc.mutex.Unlock()
	defer sc.Cancel()

	var err error
	sc.Log("closing the current session", map[string]any{
		"connection_active": conn != nil,
	}, GQLInternal)

	if conn != nil {
		if sc.client.onDisconnected != nil {
			sc.client.onDisconnected()
		}

		err = conn.Close()
	}

	if errors.Is(err, net.ErrClosed) {
		return nil
	}

	return err
}

// Send emits a message to the graphql server.
func (sc *SubscriptionContext) Send(message any, opType OperationMessageType) error {
	if conn := sc.GetWebsocketConn(); conn != nil {
		sc.Log(message, map[string]any{
			"source": "client",
		}, opType)

		return conn.WriteJSON(message)
	}

	return nil
}

// initializes the websocket connection.
func (sc *SubscriptionContext) init(parentContext context.Context) error {
	sc.Log("initialize new session", map[string]any{}, GQLInternal)
	now := time.Now()

	for {
		ctx, cancel := context.WithCancel(parentContext)

		conn, err := sc.client.createConn(ctx, sc.client.url, sc.client.websocketOptions)
		if err == nil {
			conn.SetReadLimit(sc.client.readLimit)
			// send connection init event to the server
			connectionParams := sc.client.connectionParams
			if sc.client.connectionParamsFn != nil {
				connectionParams = sc.client.connectionParamsFn()
			}

			sc.mutex.Lock()
			sc.websocketConn = conn
			sc.connectionInitAt = time.Now()
			sc.mutex.Unlock()

			err = sc.client.protocol.ConnectionInit(sc, connectionParams)
			if err == nil {
				sc.Context = ctx //nolint:fatcontext
				sc.cancel = cancel

				return nil
			}

			_ = conn.Close()
		}

		cancel()

		if parentContext.Err() != nil {
			return parentContext.Err()
		}
		if errors.Is(err, context.Canceled) {
			return err
		}

		if sc.client.retryTimeout > 0 && now.Add(sc.client.retryTimeout).Before(time.Now()) {
			sc.OnDisconnected()

			return err
		}

		sc.Log(
			fmt.Sprintf("%s. retry in %d second...", err.Error(), sc.client.retryDelay/time.Second),
			map[string]any{
				"source": "client",
			},
			GQLInternal,
		)
		if err := waitSubscriptionRetry(parentContext, sc.client.retryDelay); err != nil {
			return err
		}
	}
}

func waitSubscriptionRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// reportError associates transport and timer errors with their session so a
// retiring reader cannot restart a replacement session.
func (sc *SubscriptionContext) reportError(err error) {
	select {
	case sc.client.errorChan <- subscriptionError{session: sc, err: err}:
	case <-sc.Done():
	}
}

// run the subscription client goroutine session to receive WebSocket messages.
func (sc *SubscriptionContext) run() {
	for {
		select {
		case <-sc.Done():
			return
		default:
			var message OperationMessage
			conn := sc.GetWebsocketConn()
			if conn == nil {
				return
			}

			err := conn.ReadJSON(&message)
			if sc.IsClosed() || sc.Err() != nil {
				return
			}
			if err != nil {
				// A locally initiated handshake may receive status 1000, but
				// the reason for closing was a read timeout, so reconnect.
				if errors.Is(err, errWebsocketReadTimeout) {
					sc.Log(err, map[string]any{"source": "client"}, GQLConnectionError)
					sc.reportError(errRestartSubscriptionClient)

					return
				}
				// manual EOF check
				if errors.Is(err, io.EOF) || strings.Contains(err.Error(), "EOF") ||
					errors.Is(err, net.ErrClosed) ||
					strings.Contains(err.Error(), "connection reset by peer") {
					sc.Log(err.Error(), map[string]any{
						"source": "client",
					}, GQLConnectionError)
					sc.reportError(errRestartSubscriptionClient)

					return
				}

				if errors.Is(err, context.Canceled) {
					return
				}

				closeStatus := conn.GetCloseStatus(err)

				for _, retryCode := range sc.client.retryStatusCodes {
					if (len(retryCode) == 1 && retryCode[0] == closeStatus) ||
						(len(retryCode) >= 2 && retryCode[0] <= closeStatus && closeStatus <= retryCode[1]) {
						sc.reportError(errRestartSubscriptionClient)

						return
					}
				}

				if closeStatus < 0 {
					sc.Log(err, map[string]any{
						"source": "server",
					}, GQL_CONNECTION_ERROR)

					continue
				}

				switch websocket.StatusCode(closeStatus) {
				case websocket.StatusBadGateway,
					websocket.StatusNoStatusRcvd,
					websocket.StatusServiceRestart,
					websocket.StatusTryAgainLater,
					websocket.StatusMessageTooBig,
					websocket.StatusInvalidFramePayloadData:
					sc.Log(err, map[string]any{
						"source": "server",
					}, GQL_CONNECTION_ERROR)
					sc.reportError(errRestartSubscriptionClient)
				case websocket.StatusNormalClosure, websocket.StatusAbnormalClosure:
					// close event from websocket client, exiting...
					_ = sc.client.closeSession(sc)
				default:
					// let the user to handle unknown errors manually.
					sc.Log(err, map[string]any{
						"source": "server",
					}, GQL_CONNECTION_ERROR)
					sc.reportError(err)
				}

				return
			}

			sc.setLastReceivedMessageAt(time.Now())
			sub := sc.GetSubscription(message.ID)
			if sub == nil {
				sub = &Subscription{}
			}

			execMessage := func() {
				if err := sc.client.protocol.OnMessage(sc, *sub, message); err != nil {
					sc.reportError(err)
				}

				sc.client.checkSubscriptionStatuses(sc)
			}

			if sc.client.syncMode {
				execMessage()
			} else {
				go execMessage()
			}
		}
	}
}

// Keep alive subroutine to send ping on specified interval.
// Note that this is the keep-alive implementation of the Websocket protocol, not subscription.
func (sc *SubscriptionContext) startWebsocketKeepAlive(c WebsocketConn, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			// Ping the websocket. You might want to handle any potential errors.
			err := c.Ping()
			if err != nil {
				sc.Log("Failed to ping server", map[string]any{
					"source": "client",
				}, GQLInternal)
				sc.reportError(errRestartSubscriptionClient)

				return
			}
		case <-sc.Done():
			// If the context is cancelled, stop the pinging.
			return
		}
	}
}

// CreateWebSocketConnFunc represents the function interface to create a WebSocket connection.
type (
	CreateWebSocketConnFunc func(ctx context.Context, endpoint string, options WebsocketOptions) (WebsocketConn, error)
	handlerFunc             func(data []byte, err error) error
)

// Subscription stores the subscription declaration and its state.
type Subscription struct {
	id         string
	key        string
	payload    GraphQLRequestPayload
	handler    func(data []byte, err error)
	rawHandler handlerFunc
	status     SubscriptionStatus
}

// GetID returns the subscription ID.
func (s Subscription) GetID() string {
	return s.id
}

// It is used for searching because the subscription id is refreshed whenever the client reset.
func (s Subscription) GetKey() string {
	return s.key
}

// GetPayload returns the graphql request payload.
func (s Subscription) GetPayload() GraphQLRequestPayload {
	return s.payload
}

// GetHandler a public getter for the subscription handler.
func (s Subscription) GetHandler() func(data []byte, err error) {
	return s.handler
}

// GetStatus a public getter for the subscription status.
func (s Subscription) GetStatus() SubscriptionStatus {
	return s.status
}

// SetStatus a public getter for the subscription status.
func (s *Subscription) SetStatus(status SubscriptionStatus) {
	s.status = status
}

// The ID is newly generated to avoid subscription id conflict errors from the server.
func (s Subscription) Clone() Subscription {
	return Subscription{
		id:         uuid.NewString(),
		key:        s.key,
		status:     SubscriptionWaiting,
		payload:    s.payload,
		handler:    s.handler,
		rawHandler: s.rawHandler,
	}
}

type subscriptionError struct {
	session *SubscriptionContext
	err     error
}

// SubscriptionClient is a GraphQL subscription client.
type SubscriptionClient struct {
	url                string
	currentSession     *SubscriptionContext
	connectionParams   map[string]any
	connectionParamsFn func() map[string]any
	protocol           SubscriptionProtocol
	websocketOptions   WebsocketOptions
	createConn         CreateWebSocketConnFunc

	readLimit                       int64 // max size of response message. Default 10 MB
	retryTimeout                    time.Duration
	connectionInitialisationTimeout time.Duration
	websocketConnectionIdleTimeout  time.Duration
	websocketKeepAliveInterval      time.Duration
	retryDelay                      time.Duration

	disabledLogTypes []OperationMessageType
	log              func(args ...any)
	retryStatusCodes [][]int32
	rawSubscriptions map[string]Subscription

	// user-defined callback events
	onConnected            func()
	onConnectionAlive      func()
	onDisconnected         func()
	onError                func(sc *SubscriptionClient, err error) error
	onSubscriptionComplete func(sub Subscription)

	errorChan chan subscriptionError
	runCtx    context.Context
	cancel    context.CancelFunc
	mutex     sync.Mutex

	clientStatus           atomic.Int32
	exitWhenNoSubscription bool
	syncMode               bool
}

// NewSubscriptionClient constructs new subscription client.
func NewSubscriptionClient(url string) *SubscriptionClient {
	protocol := &subscriptionsTransportWS{}

	return &SubscriptionClient{
		url:                             url,
		readLimit:                       10 * 1024 * 1024, // set default limit 10MB
		createConn:                      newWebsocketConn,
		retryTimeout:                    time.Minute,
		connectionInitialisationTimeout: time.Minute,
		errorChan:                       make(chan subscriptionError),
		protocol:                        protocol,
		exitWhenNoSubscription:          true,
		websocketKeepAliveInterval:      0,
		retryDelay:                      1 * time.Second,
		rawSubscriptions:                make(map[string]Subscription),
		websocketOptions: WebsocketOptions{
			Subprotocols: protocol.GetSubprotocols(),
			ReadTimeout:  time.Minute,
			WriteTimeout: time.Minute,
		},
	}
}

// GetURL returns GraphQL server's URL.
func (sc *SubscriptionClient) GetURL() string {
	return sc.url
}

// GetTimeout returns write timeout of websocket client.
//
// Deprecated: use GetWriteTimeout instead.
func (sc *SubscriptionClient) GetTimeout() time.Duration {
	return sc.websocketOptions.WriteTimeout
}

// GetWriteTimeout returns write timeout of websocket client.
func (sc *SubscriptionClient) GetWriteTimeout() time.Duration {
	return sc.websocketOptions.WriteTimeout
}

// GetReadTimeout returns read timeout of websocket client.
func (sc *SubscriptionClient) GetReadTimeout() time.Duration {
	return sc.websocketOptions.ReadTimeout
}

// GetContext returns current context of subscription client.
func (sc *SubscriptionClient) GetContext() context.Context {
	currentSession := sc.getCurrentSession()
	if currentSession == nil {
		return context.Background()
	}

	return currentSession
}

// GetSubscriptions get the list of active subscriptions.
func (sc *SubscriptionClient) GetSubscriptions() map[string]Subscription {
	session := sc.getCurrentSession()
	if session != nil {
		return session.GetSubscriptions()
	}

	return sc.getRawSubscriptions()
}

// GetSubscription get the subscription state by id.
func (sc *SubscriptionClient) GetSubscription(id string) *Subscription {
	session := sc.getCurrentSession()
	if session != nil {
		return session.GetSubscription(id)
	}

	return sc.getRawSubscription(id)
}

// WithWebSocket replaces customized websocket client constructor
// In default, subscription client uses https://github.com/coder/websocket
func (sc *SubscriptionClient) WithWebSocket(fn CreateWebSocketConnFunc) *SubscriptionClient {
	sc.createConn = fn

	return sc
}

// By default the subscription client uses the subscriptions-transport-ws protocol.
func (sc *SubscriptionClient) WithProtocol(protocol SubscriptionProtocolType) *SubscriptionClient {
	switch protocol {
	case GraphQLWS:
		sc.protocol = &graphqlWS{}
	case SubscriptionsTransportWS:
		sc.protocol = &subscriptionsTransportWS{}
	default:
		panic(fmt.Sprintf("unknown subscription protocol %s", protocol))
	}

	sc.websocketOptions.Subprotocols = sc.protocol.GetSubprotocols()

	return sc
}

// WithCustomProtocol changes the subscription protocol that implements the SubscriptionProtocol interface.
func (sc *SubscriptionClient) WithCustomProtocol(
	protocol SubscriptionProtocol,
) *SubscriptionClient {
	sc.protocol = protocol
	sc.websocketOptions.Subprotocols = sc.protocol.GetSubprotocols()

	return sc
}

// WithWebSocketOptions provides options to the websocket client.
func (sc *SubscriptionClient) WithWebSocketOptions(options WebsocketOptions) *SubscriptionClient {
	if len(options.Subprotocols) == 0 {
		options.Subprotocols = sc.websocketOptions.Subprotocols
	}

	if options.ReadTimeout == 0 {
		options.ReadTimeout = sc.websocketOptions.ReadTimeout
	}

	if options.WriteTimeout == 0 {
		options.WriteTimeout = sc.websocketOptions.WriteTimeout
	}

	sc.websocketOptions = options

	return sc
}

// It's usually used for authentication handshake.
func (sc *SubscriptionClient) WithConnectionParams(
	params map[string]any,
) *SubscriptionClient {
	sc.connectionParams = params

	return sc
}

// It's suitable for short-lived access tokens that need to be refreshed frequently.
func (sc *SubscriptionClient) WithConnectionParamsFn(
	fn func() map[string]any,
) *SubscriptionClient {
	sc.connectionParamsFn = fn

	return sc
}

// WithTimeout updates read and write timeout of websocket client.
func (sc *SubscriptionClient) WithTimeout(timeout time.Duration) *SubscriptionClient {
	sc.websocketOptions.WriteTimeout = timeout
	sc.websocketOptions.ReadTimeout = timeout

	return sc
}

// WithReadTimeout updates read timeout of websocket client.
func (sc *SubscriptionClient) WithReadTimeout(timeout time.Duration) *SubscriptionClient {
	sc.websocketOptions.ReadTimeout = timeout

	return sc
}

// WithWriteTimeout updates write timeout of websocket client.
func (sc *SubscriptionClient) WithWriteTimeout(timeout time.Duration) *SubscriptionClient {
	sc.websocketOptions.WriteTimeout = timeout

	return sc
}

// WithConnectionInitialisationTimeout updates timeout for the connection initialisation.
func (sc *SubscriptionClient) WithConnectionInitialisationTimeout(
	timeout time.Duration,
) *SubscriptionClient {
	sc.connectionInitialisationTimeout = timeout

	return sc
}

// WithWebsocketConnectionIdleTimeout updates for the websocket connection idle timeout.
func (sc *SubscriptionClient) WithWebsocketConnectionIdleTimeout(
	timeout time.Duration,
) *SubscriptionClient {
	sc.websocketConnectionIdleTimeout = timeout

	return sc
}

// The zero value means unlimited timeout.
func (sc *SubscriptionClient) WithRetryTimeout(timeout time.Duration) *SubscriptionClient {
	sc.retryTimeout = timeout

	return sc
}

// WithExitWhenNoSubscription the client should exit when all subscriptions were closed.
func (sc *SubscriptionClient) WithExitWhenNoSubscription(value bool) *SubscriptionClient {
	sc.exitWhenNoSubscription = value

	return sc
}

// WithSyncMode subscription messages are executed in sequence (without goroutine).
func (sc *SubscriptionClient) WithSyncMode(value bool) *SubscriptionClient {
	sc.syncMode = value

	return sc
}

// WithKeepAlive programs the websocket to ping on the specified interval.
//
// Deprecated: rename to WithWebSocketKeepAlive to avoid confusing with the keep-alive specification of the subscription protocol.
func (sc *SubscriptionClient) WithKeepAlive(interval time.Duration) *SubscriptionClient {
	sc.websocketKeepAliveInterval = interval

	return sc
}

// WithWebSocketKeepAlive programs the websocket to ping on the specified interval.
func (sc *SubscriptionClient) WithWebSocketKeepAlive(interval time.Duration) *SubscriptionClient {
	sc.websocketKeepAliveInterval = interval

	return sc
}

// WithRetryDelay set the delay time before retrying the connection.
func (sc *SubscriptionClient) WithRetryDelay(delay time.Duration) *SubscriptionClient {
	sc.retryDelay = delay

	return sc
}

// WithLog sets logging function to print out received messages. By default, nothing is printed.
func (sc *SubscriptionClient) WithLog(logger func(args ...any)) *SubscriptionClient {
	sc.log = logger

	return sc
}

// WithoutLogTypes these operation types won't be printed.
func (sc *SubscriptionClient) WithoutLogTypes(types ...OperationMessageType) *SubscriptionClient {
	sc.disabledLogTypes = types

	return sc
}

// WithReadLimit set max size of response message.
func (sc *SubscriptionClient) WithReadLimit(limit int64) *SubscriptionClient {
	sc.readLimit = limit

	return sc
}

// the input parameter can be number string or range, e.g 4000-5000.
func (sc *SubscriptionClient) WithRetryStatusCodes(codes ...string) *SubscriptionClient {
	statusCodes, err := parseInt32Ranges(codes)
	if err != nil {
		panic(err)
	}

	sc.retryStatusCodes = statusCodes

	return sc
}

// If returns error, the websocket connection will be terminated.
func (sc *SubscriptionClient) OnError(
	onError func(sc *SubscriptionClient, err error) error,
) *SubscriptionClient {
	sc.onError = onError

	return sc
}

// OnConnected event is triggered when the websocket connected to GraphQL server successfully.
func (sc *SubscriptionClient) OnConnected(fn func()) *SubscriptionClient {
	sc.onConnected = fn

	return sc
}

// OnDisconnected event is triggered when the websocket client was disconnected.
func (sc *SubscriptionClient) OnDisconnected(fn func()) *SubscriptionClient {
	sc.onDisconnected = fn

	return sc
}

// OnConnectionAlive event is triggered when the websocket receive a connection alive message (differs per protocol).
func (sc *SubscriptionClient) OnConnectionAlive(fn func()) *SubscriptionClient {
	sc.onConnectionAlive = fn

	return sc
}

// OnSubscriptionComplete event is triggered when the subscription receives a terminated message from the server.
func (sc *SubscriptionClient) OnSubscriptionComplete(
	fn func(sub Subscription),
) *SubscriptionClient {
	sc.onSubscriptionComplete = fn

	return sc
}

func (sc *SubscriptionClient) getCurrentSession() *SubscriptionContext {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	return sc.currentSession
}

// get internal client status.
func (sc *SubscriptionClient) getClientStatus() int32 {
	return sc.clientStatus.Load()
}

// set the running atomic lock status.
func (sc *SubscriptionClient) setClientStatus(value int32) {
	sc.clientStatus.Store(value)
}

// The function returns subscription ID and error. You can use subscription ID to unsubscribe the subscription.
func (sc *SubscriptionClient) Subscribe(
	v any,
	variables map[string]any,
	handler func(message []byte, err error) error,
	options ...Option,
) (string, error) {
	return sc.do(v, variables, handler, options...)
}

// Deprecated: this is the shortcut of Subscribe method, with NewOperationName option.
func (sc *SubscriptionClient) NamedSubscribe(
	name string,
	v any,
	variables map[string]any,
	handler func(message []byte, err error) error,
	options ...Option,
) (string, error) {
	return sc.do(v, variables, handler, append(options, OperationName(name))...)
}

// Deprecated: use Exec instead.
func (sc *SubscriptionClient) SubscribeRaw(
	query string,
	variables map[string]any,
	handler func(message []byte, err error) error,
) (string, error) {
	return sc.doRaw(query, variables, "", handler)
}

// Exec sends start message to server and open a channel to receive data, with raw query.
func (sc *SubscriptionClient) Exec(
	query string,
	variables map[string]any,
	handler func(message []byte, err error) error,
) (string, error) {
	return sc.doRaw(query, variables, "", handler)
}

func (sc *SubscriptionClient) do(
	v any,
	variables map[string]any,
	handler func(message []byte, err error) error,
	options ...Option,
) (string, error) {
	query, operationName, err := ConstructSubscription(v, variables, options...)
	if err != nil {
		return "", err
	}

	return sc.doRaw(query, variables, operationName, handler)
}

func (sc *SubscriptionClient) doRaw(
	query string,
	variables map[string]any,
	operationName string,
	handler func(message []byte, err error) error,
) (string, error) {
	id := uuid.New().String()

	sub := Subscription{
		id:  id,
		key: id,
		payload: GraphQLRequestPayload{
			Query:         query,
			Variables:     variables,
			OperationName: operationName,
		},
		rawHandler: handler,
		handler: func(data []byte, err error) {
			if handlerErr := handler(data, err); handlerErr != nil {
				if session := sc.getCurrentSession(); session != nil {
					session.reportError(handlerErr)
				}
			}
		},
	}

	sc.mutex.Lock()
	sc.rawSubscriptions[id] = sub
	currentSession := sc.currentSession
	sc.mutex.Unlock()

	if currentSession != nil {
		sub.handler = currentSession.wrapHandler(sub.rawHandler)
		currentSession.SetSubscription(id, &sub)
		// if the websocket client is running and acknowledged by the server
		// start subscription immediately
		if sc.getClientStatus() == scStatusRunning && currentSession.GetAcknowledge() {
			if err := sc.protocol.Subscribe(currentSession, sub); err != nil {
				return id, err
			}
		}
	}

	return id, nil
}

func (sc *SubscriptionContext) wrapHandler(fn handlerFunc) func(data []byte, err error) {
	return func(data []byte, err error) {
		if errValue := fn(data, err); errValue != nil {
			sc.reportError(errValue)
		}
	}
}

// The input parameter is subscription ID that is returned from Subscribe function.
func (sc *SubscriptionClient) Unsubscribe(id string) error {
	if sc.getRawSubscription(id) == nil {
		return fmt.Errorf("%s: %w", id, ErrSubscriptionNotExists)
	}

	sc.mutex.Lock()
	currentSession := sc.currentSession
	delete(sc.rawSubscriptions, id)
	sc.mutex.Unlock()

	if currentSession == nil {
		return nil
	}

	sessionSub := currentSession.GetSubscription(id)
	if sessionSub == nil || sessionSub.status == SubscriptionUnsubscribed {
		return nil
	}

	var err error
	if sessionSub.status == SubscriptionRunning {
		err = sc.protocol.Unsubscribe(currentSession, *sessionSub)
	}

	sessionSub.status = SubscriptionUnsubscribed
	currentSession.SetSubscription(sessionSub.key, sessionSub)

	sc.checkSubscriptionStatuses(currentSession)

	return err
}

// Run start the WebSocket client and subscriptions.
// If the client is running, recalling this function will return errors.
// If this function is run with goroutine, it can be stopped after closed.
func (sc *SubscriptionClient) Run() error {
	return sc.RunWithContext(context.Background())
}

// RunWithContext start the WebSocket client and subscriptions.
// If the client is running, recalling this function will return errors.
// If this function is run with goroutine, it can be stopped after closed.
func (sc *SubscriptionClient) RunWithContext(ctx context.Context) error {
	if sc.getClientStatus() == scStatusRunning {
		_ = sc.Close()
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sc.mutex.Lock()
	sc.runCtx, sc.cancel = ctx, cancel
	sc.setClientStatus(0)
	sc.mutex.Unlock()

	subContext, err := sc.initNewSession(ctx)
	if err != nil {
		return err
	}

	go subContext.run()

	if sc.connectionInitialisationTimeout > 0 || sc.websocketConnectionIdleTimeout > 0 {
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()

			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					session := sc.getCurrentSession()
					if session == nil || ctx.Err() != nil {
						continue
					}

					isAcknowledge := session.GetAcknowledge()
					if sc.connectionInitialisationTimeout > 0 && !isAcknowledge &&
						time.Since(
							session.getConnectionInitAt(),
						) > sc.connectionInitialisationTimeout {
						sc.printLog("Connection initialisation timeout", map[string]any{
							"source": "client",
						}, GQLInternal)
						session.reportError(&websocket.CloseError{
							Code:   StatusConnectionInitialisationTimeout,
							Reason: "Connection initialisation timeout",
						})

						continue
					}

					if sc.websocketConnectionIdleTimeout > 0 && isAcknowledge &&
						time.Since(
							session.getLastReceivedMessageAt(),
						) > sc.websocketConnectionIdleTimeout {
						sc.printLog(
							ErrWebsocketConnectionIdleTimeout.Error(),
							map[string]any{
								"source": "client",
							},
							GQLInternal,
						)
						session.reportError(ErrWebsocketConnectionIdleTimeout)
					}
				}
			}
		}()
	}

	for {
		select {
		case <-ctx.Done():
			err = sc.closeSession(subContext)
			// Check if the cancellation came from the parent context
			if errors.Is(ctx.Err(), context.Canceled) {
				// Parent context was canceled, close gracefully without error
				return nil
			}

			// Internal cancellation, return error
			return err
		case failure := <-sc.errorChan:
			if failure.session != subContext || sc.getClientStatus() == scStatusClosing {
				continue
			}
			e := failure.err

			// stop the subscription if the error has stop message
			if errors.Is(e, ErrSubscriptionStopped) {
				return sc.closeSession(subContext)
			}

			if !errors.Is(e, errRestartSubscriptionClient) && sc.onError != nil {
				// if the user manually catch the error to decide if it can be retried.
				if err := sc.onError(sc, e); err != nil {
					_ = sc.closeSession(subContext)

					return err
				}
			}

			// if the user doesn't manually catch the error
			// the client also automatically retries the connection.
			nextSession, err := sc.initNewSession(ctx)
			if err != nil {
				_ = sc.closeSession(subContext)
				if errors.Is(err, context.Canceled) {
					return nil
				}

				return err
			}

			subContext = nextSession
			go subContext.run()
		}
	}
}

// IsWebsocketConnectionIdleTimeout checks if the input error is ErrWebsocketConnectionIdleTimeout.
func (sc *SubscriptionClient) IsWebsocketConnectionIdleTimeout(err error) bool {
	return errors.Is(err, ErrWebsocketConnectionIdleTimeout)
}

// IsConnectionInitialisationTimeoutError checks if the input error is ConnectionInitialisationTimeout.
func (sc *SubscriptionClient) IsConnectionInitialisationTimeout(err error) bool {
	return sc.GetWebSocketStatusCode(err) == StatusConnectionInitialisationTimeout
}

// IsInternalConnectionError checks if the input error is an internal error status.
func (sc *SubscriptionClient) IsInternalConnectionError(err error) bool {
	return sc.GetWebSocketStatusCode(err) == websocket.StatusInternalError
}

// IsInvalidMessageError checks if the input error is an invalid message status.
func (sc *SubscriptionClient) IsInvalidMessageError(err error) bool {
	return sc.GetWebSocketStatusCode(err) == StatusInvalidMessage
}

// IsTooManyInitialisationRequests checks if the input error has a TooManyInitialisationRequests status.
func (sc *SubscriptionClient) IsTooManyInitialisationRequests(err error) bool {
	return sc.GetWebSocketStatusCode(err) == StatusTooManyInitialisationRequests
}

// IsStatusSubscriberAlreadyExists checks if the input error has a SubscriberAlreadyExists status.
func (sc *SubscriptionClient) IsStatusSubscriberAlreadyExists(err error) bool {
	return sc.GetWebSocketStatusCode(err) == StatusSubscriberAlreadyExists
}

// IsUnauthorized checks if the input error is unauthorized.
func (sc *SubscriptionClient) IsUnauthorized(err error) bool {
	statusCode := sc.GetWebSocketStatusCode(err)

	return statusCode == StatusUnauthorized || statusCode == StatusForbidden
}

// GetWebSocketStatusCode gets the status code of the Websocket error.
func (sc *SubscriptionClient) GetWebSocketStatusCode(err error) websocket.StatusCode {
	session := sc.getCurrentSession()
	if session != nil {
		conn := session.GetWebsocketConn()
		if conn != nil {
			return websocket.StatusCode(conn.GetCloseStatus(err))
		}
	}

	return websocket.CloseStatus(err)
}

// Close closes all subscription channel and websocket as well.
func (sc *SubscriptionClient) Close() error {
	return sc.closeSession(nil)
}

func (sc *SubscriptionClient) closeSession(expected *SubscriptionContext) error {
	sc.mutex.Lock()
	session := sc.currentSession
	if sc.getClientStatus() == scStatusClosing || (expected != nil && expected != session) {
		sc.mutex.Unlock()

		return nil
	}
	sc.setClientStatus(scStatusClosing)
	sc.currentSession = nil
	cancel := sc.cancel
	sc.mutex.Unlock()

	// Cancelling WebSocket I/O first can close the TCP connection before we
	// write a Close frame. Cancel this run only after closing the session.
	if cancel != nil {
		defer cancel()
	}
	sc.printLog("close the subscription client", map[string]any{}, GQLInternal)

	if session == nil {
		return nil
	}

	unsubscribeErrors := make(map[string]error)
	conn := session.GetWebsocketConn()
	if conn == nil {
		return nil
	}

	var protocolCloseError error
	// An externally cancelled run cannot send GraphQL messages using the
	// cancelled write context. The transport close has its own timeout.
	if session.Err() == nil {
		for key, sub := range session.GetSubscriptions() {
			if sub.status == SubscriptionRunning {
				if err := sc.protocol.Unsubscribe(session, sub); err != nil &&
					!errors.Is(err, net.ErrClosed) &&
					!errors.Is(err, context.Canceled) {
					unsubscribeErrors[key] = err
				}
			}
		}
		protocolCloseError = sc.protocol.Close(session)
	}
	closeError := session.Close()

	if len(unsubscribeErrors) > 0 {
		return Error{
			Message: "failed to close the subscription client",
			Extensions: map[string]any{
				"unsubscribe": unsubscribeErrors,
				"protocol":    protocolCloseError,
				"close":       closeError,
			},
		}
	}

	return nil
}

// create a new subscription context to start a new session.
func (sc *SubscriptionClient) initNewSession(ctx context.Context) (*SubscriptionContext, error) {
	// make sure that the current session was closed
	currentSession := sc.getCurrentSession()
	if currentSession != nil {
		_ = currentSession.Close()
		if err := waitSubscriptionRetry(ctx, sc.retryDelay); err != nil {
			return nil, err
		}
	}

	subContext := &SubscriptionContext{
		client:        sc,
		sessionID:     uuid.New(),
		subscriptions: make(map[string]Subscription),
	}

	for key, sub := range sc.getRawSubscriptions() {
		newSubscription := sub.Clone()
		newSubscription.handler = subContext.wrapHandler(newSubscription.rawHandler)
		subContext.SetSubscription(key, &newSubscription)
	}

	if err := subContext.init(ctx); err != nil {
		return nil, fmt.Errorf("retry timeout, %w", err)
	}

	conn := subContext.GetWebsocketConn()
	if conn == nil {
		return nil, errors.New("the websocket connection hasn't been created")
	}

	sc.mutex.Lock()
	if sc.runCtx != ctx || sc.getClientStatus() == scStatusClosing || ctx.Err() != nil {
		sc.mutex.Unlock()
		_ = subContext.Close()

		return nil, context.Canceled
	}
	sc.currentSession = subContext
	sc.setClientStatus(scStatusRunning)
	sc.mutex.Unlock()

	if sc.websocketKeepAliveInterval > 0 {
		go subContext.startWebsocketKeepAlive(conn, sc.websocketKeepAliveInterval)
	}

	return subContext, nil
}

func (sc *SubscriptionClient) getRawSubscription(id string) *Subscription {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	if sub, ok := sc.rawSubscriptions[id]; ok {
		return &sub
	}

	return nil
}

func (sc *SubscriptionClient) getRawSubscriptions() map[string]Subscription {
	sc.mutex.Lock()
	defer sc.mutex.Unlock()

	result := make(map[string]Subscription)

	maps.Copy(result, sc.rawSubscriptions)

	return result
}

func (sc *SubscriptionClient) checkSubscriptionStatuses(session *SubscriptionContext) {
	// close the client if there is no running subscription
	if sc.exitWhenNoSubscription && session.GetSubscriptionsLength([]SubscriptionStatus{
		SubscriptionRunning,
		SubscriptionWaiting,
	}) == 0 {
		session.Log("no running subscription. exiting...", map[string]any{
			"source": "client",
		}, GQLInternal)
		_ = sc.closeSession(session)
	}
}

// prints condition logging with message type filters.
func (sc *SubscriptionClient) printLog(
	message any,
	metadata map[string]any,
	opType OperationMessageType,
) {
	if sc.log == nil {
		return
	}

	if slices.Contains(sc.disabledLogTypes, opType) {
		return
	}

	metadata["type"] = opType
	sc.log(message, metadata)
}

// The payload format of both subscriptions-transport-ws and graphql-ws are the same.
func connectionInit(conn *SubscriptionContext, connectionParams map[string]any) error {
	var bParams []byte = nil
	var err error

	if connectionParams != nil {
		bParams, err = json.Marshal(connectionParams)
		if err != nil {
			return err
		}
	}

	// send connection_init event to the server
	msg := OperationMessage{
		Type:    GQLConnectionInit,
		Payload: bParams,
	}

	return conn.Send(msg, GQLConnectionInit)
}

func parseInt32Ranges(codes []string) ([][]int32, error) {
	statusCodes := make([][]int32, 0, len(codes))

	for _, c := range codes {
		sRange := strings.Split(c, "-")
		iRange := make([]int32, len(sRange))

		for j, sCode := range sRange {
			i, err := strconv.ParseInt(sCode, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("invalid status code; input: %s", sCode)
			}

			iRange[j] = int32(i)
		}

		if len(iRange) > 0 {
			statusCodes = append(statusCodes, iRange)
		}
	}

	return statusCodes, nil
}

// default websocket handler implementation using https://github.com/coder/websocket
type WebsocketHandler struct {
	*websocket.Conn

	// The unique id of the current websocket connections.
	// The ID will be generated whenever initializing a new Websocket connection.
	id uuid.UUID

	ctx          context.Context
	readTimeout  time.Duration
	writeTimeout time.Duration
}

// GetID gets the identity of the Websocket connection.
func (wh WebsocketHandler) GetID() uuid.UUID {
	return wh.id
}

// WriteJSON implements the function to encode and send message in json format to the server.
func (wh *WebsocketHandler) WriteJSON(v any) error {
	ctx, cancel := context.WithTimeout(wh.ctx, wh.writeTimeout)
	defer cancel()

	return wsjson.Write(ctx, wh.Conn, v)
}

// ReadJSON implements the function to decode the json message from the server.
func (wh *WebsocketHandler) ReadJSON(v any) error {
	// coder/websocket tears down the transport when a read context ends.
	// Let the session manage cancellation and try the handshake first on a
	// read timeout. Keep a hard cancellation in case transport I/O stalls.
	ctx, cancel := context.WithCancel(context.WithoutCancel(wh.ctx))
	defer cancel()

	timedOut := make(chan struct{})
	timer := time.AfterFunc(wh.readTimeout, func() {
		defer close(timedOut)
		// coder/websocket Close allows 5s each for writing and waiting for
		// the peer. Cancel an outstanding read if that budget is exhausted.
		fallback := time.AfterFunc(10*time.Second, cancel)
		defer fallback.Stop()
		_ = wh.Close()
	})
	err := wsjson.Read(ctx, wh.Conn, v)
	if !timer.Stop() {
		<-timedOut

		return errWebsocketReadTimeout
	}

	return err
}

// Ping sends a ping to the peer and waits for a pong.
func (wh *WebsocketHandler) Ping() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	return wh.Conn.Ping(ctx)
}

// Close implements the function to close the websocket connection.
func (wh *WebsocketHandler) Close() error {
	defaultWebSocketStats.AddClosedConnection(wh.id)

	return wh.Conn.Close(websocket.StatusNormalClosure, "close websocket")
}

// GetCloseStatus tries to get WebSocket close status from error
// https://www.iana.org/assignments/websocket/websocket.xhtml
func (wh *WebsocketHandler) GetCloseStatus(err error) int32 {
	// context timeout error returned from ReadJSON or WriteJSON
	// try to ping the server, if failed return abnormal closeure error
	if errors.Is(err, context.DeadlineExceeded) {
		if pingErr := wh.Ping(); pingErr != nil {
			return int32(websocket.StatusNoStatusRcvd)
		}

		return -1
	}

	code := websocket.CloseStatus(err)
	if code == -1 && strings.Contains(err.Error(), "received header with unexpected rsv bits") {
		return int32(websocket.StatusNormalClosure)
	}

	return int32(code)
}

// which uses https://github.com/coder/websocket library.
func newWebsocketConn(
	ctx context.Context,
	endpoint string,
	options WebsocketOptions,
) (WebsocketConn, error) {
	opts := &websocket.DialOptions{
		Subprotocols:         options.Subprotocols,
		HTTPClient:           options.HTTPClient,
		HTTPHeader:           options.HTTPHeader,
		Host:                 options.Host,
		CompressionMode:      options.CompressionMode,
		CompressionThreshold: options.CompressionThreshold,
	}

	c, _, err := websocket.Dial(ctx, endpoint, opts) //nolint:bodyclose
	if err != nil {
		return nil, err
	}

	id := uuid.New()
	defaultWebSocketStats.AddActiveConnection(id)

	return &WebsocketHandler{
		Conn:         c,
		id:           id,
		ctx:          ctx,
		readTimeout:  options.ReadTimeout,
		writeTimeout: options.WriteTimeout,
	}, nil
}

// WebsocketOptions allows implementation agnostic configuration of the websocket client.
type WebsocketOptions struct {
	// HTTPClient is used for the connection.
	// Its Transport must return writable bodies for WebSocket handshakes.
	// http.Transport does beginning with Go 1.12.
	HTTPClient *http.Client

	// HTTPHeader specifies the HTTP headers included in the handshake request.
	HTTPHeader http.Header

	// Host optionally overrides the Host HTTP header to send. If empty, the value
	// of URL.Host will be used.
	Host string

	// CompressionMode controls the compression mode.
	// Defaults to CompressionDisabled.
	//
	// See docs on CompressionMode for details.
	CompressionMode websocket.CompressionMode

	// CompressionThreshold controls the minimum size of a message before compression is applied.
	//
	// Defaults to 512 bytes for CompressionNoContextTakeover and 128 bytes
	// for CompressionContextTakeover.
	CompressionThreshold int

	// ReadTimeout controls the read timeout of the websocket connection.
	ReadTimeout time.Duration

	// WriteTimeout controls the read timeout of the websocket connection.
	WriteTimeout time.Duration

	// Subprotocols hold subprotocol names of the subscription transport
	// The graphql server depends on the Sec-WebSocket-Protocol header to return the correct message specification
	Subprotocols []string
}
