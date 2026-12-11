package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	entityactions "github.com/hapyco/dygo/internal/actions"
	"github.com/hapyco/dygo/internal/auth"
	"github.com/hapyco/dygo/internal/db"
	"github.com/hapyco/dygo/internal/dygodata"
	filedata "github.com/hapyco/dygo/internal/files"
	importsvc "github.com/hapyco/dygo/internal/imports"
	jobstore "github.com/hapyco/dygo/internal/jobs/store"
	"github.com/hapyco/dygo/internal/notifications"
	"github.com/hapyco/dygo/internal/permissions"
	"github.com/hapyco/dygo/internal/recordquery"
	"github.com/hapyco/dygo/internal/recordsecret"
	"github.com/hapyco/dygo/internal/reserved"
	"github.com/hapyco/dygo/internal/studiostate"
	"github.com/hapyco/dygo/pkg/dygo"
)

const shutdownTimeout = 5 * time.Second
const sessionCookieName = "dygo_session"

// Options configures the dygo HTTP server.
type Options struct {
	Address         string
	DatabaseURL     string
	FileStorageRoot string
	Auth            AuthStore
	Metadata        MetadataStore
	Pages           PageStore
	Records         RecordStore
	Activity        ActivityStore
	Notifications   NotificationStore
	StudioState     StudioStateStore
	Permissions     PermissionChecker
	RecordHooks     *db.RecordHookRegistry
	ActionRegistry  *entityactions.Registry
	EntityActions   EntityActionExecutor
	Files           dygo.FileData
	Imports         ImportStore
	Studio          http.Handler
	OnReady         func(string) error
}

// AuthStore is the runtime auth behavior used by HTTP handlers.
type AuthStore interface {
	Login(context.Context, auth.LoginRequest) (auth.LoginResult, error)
	CurrentUser(context.Context, string) (auth.User, error)
	Logout(context.Context, string) error
}

// MetadataStore is the runtime metadata behavior used by HTTP handlers.
type MetadataStore interface {
	ListApps(context.Context) ([]db.MetadataApp, error)
	GetApp(context.Context, string) (db.MetadataApp, error)
	ListEntities(context.Context) ([]db.MetadataEntity, error)
	GetEntityMeta(context.Context, string) (db.MetadataEntityMeta, error)
}

// PageStore is the persisted Page metadata used by Studio routing and renderers.
type PageStore interface {
	ListPages(context.Context) ([]db.MetadataPage, error)
	GetPage(context.Context, string, string) (db.MetadataPage, error)
}

// RecordStore is the runtime Record behavior used by HTTP handlers.
type RecordStore interface {
	ListRecords(context.Context, string, db.RecordListParams) (db.RecordListResult, error)
	GetRecord(context.Context, string, int64) (db.Record, error)
	FindRecord(context.Context, string, db.RecordInput) (db.Record, error)
	GetSingleRecord(context.Context, string) (db.Record, error)
	CreateRecord(context.Context, string, db.RecordInput) (db.Record, error)
	UpdateRecord(context.Context, string, int64, db.RecordInput) (db.Record, error)
	UpdateSingleRecord(context.Context, string, db.RecordInput) (db.Record, error)
	DeleteRecord(context.Context, string, int64) error
}

// ActivityStore is the runtime Activity behavior used by HTTP handlers.
type ActivityStore interface {
	ListRecordActivity(context.Context, string, int64, db.RecordListParams) (db.ActivityListResult, error)
}

// NotificationStore is the authenticated user's notification inbox behavior.
type NotificationStore interface {
	ListUnread(context.Context, int64, int) ([]notifications.Notification, error)
	UnreadCount(context.Context, int64) (int64, error)
	MarkRead(context.Context, int64, int64, time.Time) (notifications.Notification, error)
	DeepLink(context.Context, int64, int64) (string, error)
}

// ActivityCommentStore appends user comments to a Record timeline.
type ActivityCommentStore interface {
	AddComment(context.Context, string, int64, string) error
}

// EntityActionExecutor runs one registered Entity action.
type EntityActionExecutor interface {
	Execute(context.Context, string, string, dygo.Actor, []int64, json.RawMessage) (any, error)
}

// PermissionChecker is the authorization behavior used by HTTP handlers.
type PermissionChecker interface {
	Can(context.Context, permissions.Request) error
	Authorize(context.Context, dygo.PermissionRequest) error
}

// NewRouter creates the dygo HTTP router.
func NewRouter(options ...Options) http.Handler {
	var opts Options
	if len(options) > 0 {
		opts = options[0]
	}
	router := chi.NewRouter()
	router.Get("/health", healthHandler)
	router.Route("/api/v1", func(api chi.Router) {
		registerAuthRoutes(api, opts.Auth)
		api.Group(func(protected chi.Router) {
			protected.Use(authMiddleware(opts.Auth))
			registerBootRoutes(protected, opts.Records, opts.Pages, opts.Permissions)
			registerPlatformRoutes(protected)
			registerMetadataRoutes(protected, opts.Metadata, opts.Permissions, opts.ActionRegistry)
			registerPageRoutes(protected, opts.Pages, opts.Permissions)
			registerNotificationRoutes(protected, opts.Notifications)
			registerStudioStateRoutes(protected, opts.StudioState)
			registerRecordRoutes(protected, opts)
			registerFileRoutes(protected, opts.Files)
			registerImportRoutes(protected, opts.Imports)
		})
	})
	if opts.Studio != nil {
		router.NotFound(studioNotFoundHandler(opts.Studio))
	}
	return router
}

// NewStudioDevProxy proxies Studio UI requests to a frontend development server.
func NewStudioDevProxy(target string) (http.Handler, error) {
	studioURL, err := url.Parse(strings.TrimSpace(target))
	if err != nil {
		return nil, fmt.Errorf("parse studio dev url: %w", err)
	}
	if studioURL.Scheme == "" || studioURL.Host == "" {
		return nil, fmt.Errorf("studio dev url must include scheme and host")
	}
	return httputil.NewSingleHostReverseProxy(studioURL), nil
}

func studioNotFoundHandler(studio http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		studio.ServeHTTP(w, r)
	}
}

// Serve starts the dygo HTTP server on address and blocks until it exits.
func Serve(ctx context.Context, options Options) error {
	if ctx == nil {
		return fmt.Errorf("context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if options.Address == "" {
		return fmt.Errorf("server address is required")
	}

	if options.Metadata == nil {
		if options.DatabaseURL == "" {
			return fmt.Errorf("database url is required")
		}
		pool, err := db.OpenRuntimePool(ctx, options.DatabaseURL)
		if err != nil {
			return fmt.Errorf("open runtime database: %w", err)
		}
		defer pool.Close()
		authService := auth.NewService(pool)
		authService.SessionWriter = db.NewAuthSessionWriter(pool)
		options.Auth = authService
		options.Metadata = db.NewMetadataReader(pool)
		options.Pages = db.NewMetadataReader(pool)
		if options.RecordHooks != nil {
			options.Records = db.NewRecordStoreWithHooks(pool, options.RecordHooks)
		} else {
			options.Records = db.NewRecordStore(pool)
		}
		options.Activity = db.NewActivityReader(pool)
		options.Notifications = notifications.NewStore(pool)
		options.StudioState = studiostate.New(pool)
		checker := permissions.NewChecker(pool)
		options.Permissions = checker
		jobs, jobErr := jobstore.New(pool)
		if jobErr != nil {
			return fmt.Errorf("configure jobs: %w", jobErr)
		}
		if options.Files == nil {
			storageRoot := options.FileStorageRoot
			if storageRoot == "" {
				storageRoot = filepath.Join(".dygo", "files")
			}
			blobs, blobErr := filedata.NewLocalBlobStore(storageRoot)
			if blobErr != nil {
				return fmt.Errorf("configure file storage: %w", blobErr)
			}
			options.Files = filedata.NewService(pool, blobs, dygodata.NewJobData(jobs), checker, options.RecordHooks)
		}
		if options.Imports == nil {
			options.Imports = func(actor dygo.Actor) dygo.ImportData { return importsvc.NewService(pool, actor) }
		}
		if options.ActionRegistry != nil {
			options.EntityActions = entityactions.Executor{DB: pool, Registry: options.ActionRegistry, RecordHooks: options.RecordHooks, Authorizer: checker, Files: options.Files}
		}
	}

	listener, err := net.Listen("tcp", options.Address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", options.Address, err)
	}
	if options.OnReady != nil {
		if err := options.OnReady(options.Address); err != nil {
			_ = listener.Close()
			return fmt.Errorf("notify server ready: %w", err)
		}
		options.OnReady = nil
	}

	return ServeListener(ctx, listener, options)
}

// ServeListener starts the dygo HTTP server on an existing listener.
func ServeListener(ctx context.Context, listener net.Listener, options ...Options) error {
	if ctx == nil {
		return fmt.Errorf("context is required")
	}
	if listener == nil {
		return fmt.Errorf("listener is required")
	}
	var opts Options
	if len(options) > 0 {
		opts = options[0]
	}

	httpServer := &http.Server{
		Handler:     NewRouter(opts),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}

	done := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			done <- nil
			return
		}
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("serve http: %w", err)
		}
		return nil
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
			return fmt.Errorf("shutdown http server: %w", err)
		}
		if err := <-done; err != nil {
			return fmt.Errorf("serve http: %w", err)
		}
		return nil
	}
}

func healthHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

type platformConfig struct {
	RecordList recordquery.Policy `json:"record-list"`
}

func registerPlatformRoutes(router chi.Router) {
	router.Get("/platform", platformHandler)
}

func platformHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, dataEnvelope{Data: platformConfig{RecordList: recordquery.ListPolicy()}})
}

type authContextKey struct{}
type authTokenContextKey struct{}

type authHandler struct {
	store AuthStore
}

func registerAuthRoutes(router chi.Router, store AuthStore) {
	handler := authHandler{store: store}
	router.Post("/auth/login", handler.login)
	router.Group(func(protected chi.Router) {
		protected.Use(authMiddleware(store))
		protected.Post("/auth/logout", handler.logout)
		protected.Get("/auth/me", handler.me)
	})
}

func authMiddleware(store AuthStore) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if store == nil {
				writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{
					Code:    "service_unavailable",
					Message: "auth store is unavailable",
				}})
				return
			}
			cookie, err := r.Cookie(sessionCookieName)
			if err != nil || strings.TrimSpace(cookie.Value) == "" {
				writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
				return
			}
			user, err := store.CurrentUser(r.Context(), cookie.Value)
			if err != nil {
				writeAuthError(w, err)
				return
			}
			ctx := context.WithValue(r.Context(), authContextKey{}, user)
			ctx = context.WithValue(ctx, authTokenContextKey{}, cookie.Value)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func (h authHandler) login(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	input, err := decodeLoginInput(r)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	result, err := h.store.Login(r.Context(), input)
	if err != nil {
		writeAuthError(w, err)
		return
	}
	http.SetCookie(w, sessionCookie(result.Token, result.ExpiresAt, input.Remember, isHTTPS(r)))
	writeJSON(w, http.StatusOK, dataEnvelope{Data: result.User})
}

func (h authHandler) logout(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	token, ok := sessionTokenFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return
	}
	if err := h.store.Logout(r.Context(), token); err != nil {
		writeAuthError(w, err)
		return
	}
	http.SetCookie(w, expiredSessionCookie(isHTTPS(r)))
	writeJSON(w, http.StatusOK, dataEnvelope{Data: map[string]any{"logged-out": true}})
}

func (h authHandler) me(w http.ResponseWriter, r *http.Request) {
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: user})
}

func (h authHandler) requireStore(w http.ResponseWriter) bool {
	if h.store != nil {
		return false
	}
	writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{
		Code:    "service_unavailable",
		Message: "auth store is unavailable",
	}})
	return true
}

// CurrentUserFromContext returns the authenticated user stored by auth middleware.
func CurrentUserFromContext(ctx context.Context) (auth.User, bool) {
	user, ok := ctx.Value(authContextKey{}).(auth.User)
	return user, ok
}

func sessionTokenFromContext(ctx context.Context) (string, bool) {
	token, ok := ctx.Value(authTokenContextKey{}).(string)
	return token, ok
}

func decodeLoginInput(r *http.Request) (auth.LoginRequest, error) {
	var envelope struct {
		Data auth.LoginRequest `json:"data"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		if errors.Is(err, io.EOF) {
			return auth.LoginRequest{}, auth.Error{Code: auth.ErrorInvalidRequest, Message: "request body is required"}
		}
		return auth.LoginRequest{}, auth.Error{Code: auth.ErrorInvalidRequest, Message: "request body must be valid JSON", Err: err}
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return auth.LoginRequest{}, auth.Error{Code: auth.ErrorInvalidRequest, Message: "request body must contain one JSON object", Err: err}
	}
	if strings.TrimSpace(envelope.Data.Email) == "" || strings.TrimSpace(envelope.Data.Password) == "" {
		return auth.LoginRequest{}, auth.Error{Code: auth.ErrorInvalidRequest, Message: "email and password are required"}
	}
	return envelope.Data, nil
}

func sessionCookie(token string, expiresAt time.Time, remember bool, secure bool) *http.Cookie {
	cookie := &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	}
	if remember {
		cookie.Expires = expiresAt
	}
	return cookie
}

func expiredSessionCookie(secure bool) *http.Cookie {
	return &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	}
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil
}

func writeAuthError(w http.ResponseWriter, err error) {
	var authErr auth.Error
	if !errors.As(err, &authErr) {
		writeErrorEnvelope(w, http.StatusInternalServerError, "internal_error", "auth request failed", nil)
		return
	}
	status := http.StatusInternalServerError
	message := authErr.Message
	details := authErr.Details
	switch authErr.Code {
	case auth.ErrorInvalidRequest:
		status = http.StatusBadRequest
	case auth.ErrorInvalidCredentials, auth.ErrorUnauthenticated:
		status = http.StatusUnauthorized
	case auth.ErrorSchemaNotReady:
		status = http.StatusConflict
	case auth.ErrorAlreadyExists:
		status = http.StatusConflict
	case auth.ErrorInternal:
		status = http.StatusInternalServerError
		message = "auth request failed"
		details = nil
	}
	writeErrorEnvelope(w, status, authErr.Code, message, details)
}

type dataEnvelope struct {
	Data   any          `json:"data"`
	Dialog *dygo.Dialog `json:"dialog,omitempty"`
	Toast  *dygo.Toast  `json:"toast,omitempty"`
}

type bootDefaults struct {
	Home string `json:"home"`
}

type bootPayload struct {
	User     auth.User    `json:"user"`
	Defaults bootDefaults `json:"defaults"`
	Pages    []pageClaim  `json:"pages"`
}

type bootHandler struct {
	store       RecordStore
	pages       PageStore
	permissions PermissionChecker
}

type pageClaim struct {
	App   string `json:"app"`
	Key   string `json:"key"`
	Path  string `json:"path"`
	Label string `json:"label,omitempty"`
	Icon  string `json:"icon,omitempty"`
}

func registerBootRoutes(router chi.Router, store RecordStore, pages PageStore, checker PermissionChecker) {
	handler := bootHandler{store: store, pages: pages, permissions: checker}
	router.Get("/boot", handler.boot)
}

func (h bootHandler) boot(w http.ResponseWriter, r *http.Request) {
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return
	}
	if h.pages == nil || h.permissions == nil {
		writeErrorEnvelope(w, http.StatusServiceUnavailable, "service_unavailable", "Studio access metadata is unavailable", nil)
		return
	}
	if err := h.permissions.Authorize(r.Context(), pagePermissionRequest(user, "studio", "home", dygo.ActionRead)); err != nil {
		writePermissionError(w, err)
		return
	}

	pages, err := h.pages.ListPages(r.Context())
	if err != nil {
		writeAPIError(w, err, "", "")
		return
	}
	claims := make([]pageClaim, 0, len(pages))
	for _, page := range pages {
		claims = append(claims, pageClaim{App: page.App.Name, Key: page.Key, Path: page.Path, Label: page.Label, Icon: page.Icon})
	}

	home, err := h.homeDefault(r.Context())
	if err != nil {
		writeRecordError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, dataEnvelope{Data: bootPayload{
		User:     user,
		Defaults: bootDefaults{Home: home},
		Pages:    claims,
	}})
}

func (h bootHandler) homeDefault(ctx context.Context) (string, error) {
	if h.store == nil {
		return "/", nil
	}

	record, err := h.store.GetSingleRecord(ctx, "configuration")
	if err != nil {
		var recordErr db.RecordError
		if errors.As(err, &recordErr) && (recordErr.Code == db.RecordErrorNotFound || recordErr.Code == db.RecordErrorInvalidRequest) {
			return "/", nil
		}
		return "", err
	}

	return normalizeBootHome(record["home"]), nil
}

func normalizeBootHome(value any) string {
	home, ok := value.(string)
	if !ok {
		return "/"
	}

	home = strings.TrimSpace(home)
	if home == "" || !strings.HasPrefix(home, "/") || strings.HasPrefix(home, "//") {
		return "/"
	}

	parsed, err := url.Parse(home)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" {
		return "/"
	}

	firstSegment := strings.Trim(strings.Split(strings.TrimPrefix(parsed.Path, "/"), "/")[0], " ")
	if firstSegment != "" && reserved.IsSlug(firstSegment) {
		return "/"
	}

	return home
}

type listEnvelope struct {
	Data   any          `json:"data"`
	Meta   any          `json:"meta"`
	Dialog *dygo.Dialog `json:"dialog,omitempty"`
	Toast  *dygo.Toast  `json:"toast,omitempty"`
}

type recordListMeta struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
	Count  int `json:"count"`
	Total  int `json:"total,omitempty"`
}

type errorEnvelope struct {
	Error apiError `json:"error"`
}

type apiError struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
	Dialog  *dygo.Dialog   `json:"dialog,omitempty"`
	Toast   *dygo.Toast    `json:"toast,omitempty"`
}

func writeErrorEnvelope(w http.ResponseWriter, status int, code string, message string, details map[string]any) {
	writeJSON(w, status, errorEnvelope{Error: apiError{
		Code:    code,
		Message: message,
		Details: details,
	}})
}

type metadataHandler struct {
	store       MetadataStore
	permissions PermissionChecker
	actions     *entityactions.Registry
}

func registerMetadataRoutes(router chi.Router, store MetadataStore, checker PermissionChecker, actions *entityactions.Registry) {
	handler := metadataHandler{store: store, permissions: checker, actions: actions}
	router.Get("/apps", handler.listApps)
	router.Get("/apps/{app}", handler.getApp)
	router.Get("/entities", handler.listEntities)
	router.Get("/entities/{entity}/meta", handler.getEntityMeta)
}

type pageHandler struct {
	store       PageStore
	permissions PermissionChecker
}

func registerPageRoutes(router chi.Router, store PageStore, checker PermissionChecker) {
	handler := pageHandler{store: store, permissions: checker}
	router.Get("/pages", handler.list)
	router.Get("/pages/{app}/{page}", handler.get)
}

func (h pageHandler) list(w http.ResponseWriter, r *http.Request) {
	user, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	pages, err := h.store.ListPages(r.Context())
	if err != nil {
		writeAPIError(w, err, "", "")
		return
	}
	resources := make([]dygo.Resource, len(pages))
	for i, page := range pages {
		resources[i] = dygo.Resource{Kind: dygo.ResourcePage, App: page.App.Name, Name: page.Key}
	}
	allowed, err := canReadMany(r.Context(), h.permissions, user, resources)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	visible := make([]db.MetadataPage, 0, len(pages))
	for i, page := range pages {
		if allowed[i] {
			visible = append(visible, page)
		}
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: visible})
}

func (h pageHandler) get(w http.ResponseWriter, r *http.Request) {
	user, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	appName := chi.URLParam(r, "app")
	pageKey := chi.URLParam(r, "page")
	page, err := h.store.GetPage(r.Context(), appName, pageKey)
	if err != nil {
		writeAPIError(w, err, "page", appName+"/"+pageKey)
		return
	}
	if err := h.permissions.Authorize(r.Context(), pagePermissionRequest(user, appName, pageKey, dygo.ActionRead)); err != nil {
		writePermissionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: page})
}

func (h pageHandler) currentUser(w http.ResponseWriter, r *http.Request) (auth.User, bool) {
	if h.store == nil || h.permissions == nil {
		writeErrorEnvelope(w, http.StatusServiceUnavailable, "service_unavailable", "Page metadata is unavailable", nil)
		return auth.User{}, false
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return auth.User{}, false
	}
	return user, true
}

func pagePermissionRequest(user auth.User, appName string, pageKey string, action dygo.Action) dygo.PermissionRequest {
	return dygo.PermissionRequest{
		Actor:    dygo.Actor{UserID: user.ID, Administrator: user.Administrator},
		Resource: dygo.Resource{Kind: dygo.ResourcePage, App: appName, Name: pageKey},
		Action:   action,
	}
}

func (h metadataHandler) listApps(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	user, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	apps, err := h.store.ListApps(r.Context())
	if err != nil {
		writeAPIError(w, err, "", "")
		return
	}
	canReadApps, err := h.canReadEntity(r.Context(), user, "app")
	if err != nil {
		writePermissionError(w, err)
		return
	}
	if canReadApps {
		writeJSON(w, http.StatusOK, dataEnvelope{Data: apps})
		return
	}
	entities, err := h.store.ListEntities(r.Context())
	if err != nil {
		writeAPIError(w, err, "", "")
		return
	}
	visibleApps, err := h.visibleAppNames(r.Context(), user, entities)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	filtered := make([]db.MetadataApp, 0, len(apps))
	for _, app := range apps {
		if visibleApps[app.Name] {
			filtered = append(filtered, app)
		}
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: filtered})
}

func (h metadataHandler) getApp(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	user, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	name := chi.URLParam(r, "app")
	app, err := h.store.GetApp(r.Context(), name)
	if err != nil {
		writeAPIError(w, err, "app", name)
		return
	}
	canReadApps, err := h.canReadEntity(r.Context(), user, "app")
	if err != nil {
		writePermissionError(w, err)
		return
	}
	if !canReadApps {
		entities, err := h.store.ListEntities(r.Context())
		if err != nil {
			writeAPIError(w, err, "", "")
			return
		}
		visibleApps, err := h.visibleAppNames(r.Context(), user, entities)
		if err != nil {
			writePermissionError(w, err)
			return
		}
		if !visibleApps[app.Name] {
			writePermissionError(w, permissions.Error{Code: permissions.ErrorDenied, Message: "permission denied", Details: map[string]any{"app": name}})
			return
		}
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: app})
}

func (h metadataHandler) listEntities(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	user, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	entities, err := h.store.ListEntities(r.Context())
	if err != nil {
		writeAPIError(w, err, "", "")
		return
	}
	filtered, err := h.readableEntities(r.Context(), user, entities)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: filtered})
}

func (h metadataHandler) getEntityMeta(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	user, ok := h.currentUser(w, r)
	if !ok {
		return
	}
	name := chi.URLParam(r, "entity")
	meta, err := h.store.GetEntityMeta(r.Context(), name)
	if err != nil {
		writeAPIError(w, err, "entity", name)
		return
	}
	if meta.IsPrivate {
		writeErrorEnvelope(w, http.StatusForbidden, "forbidden", "private Entity", nil)
		return
	}
	canRead, err := h.canReadEntity(r.Context(), user, meta.RouteSlug())
	if err != nil {
		writePermissionError(w, err)
		return
	}
	if !canRead {
		writePermissionError(w, permissions.Error{Code: permissions.ErrorDenied, Message: "permission denied", Details: map[string]any{"entity": name, "action": permissions.ActionRead}})
		return
	}
	if h.actions != nil {
		actor := dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator}
		meta.Actions = nil
		for _, action := range h.actions.Definitions(meta.App.Name, meta.Key) {
			err := h.permissions.Authorize(r.Context(), dygo.PermissionRequest{
				Actor: actor, Resource: dygo.Resource{Kind: dygo.ResourceEntity, App: meta.App.Name, Name: meta.Key},
				Action: dygo.Action(action.Name),
			})
			if permissions.IsDenied(err) {
				continue
			}
			if err != nil {
				writePermissionError(w, err)
				return
			}
			meta.Actions = append(meta.Actions, action)
		}
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: meta})
}

func (h metadataHandler) requireStore(w http.ResponseWriter) bool {
	if h.store != nil {
		return false
	}
	writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{
		Code:    "service_unavailable",
		Message: "metadata store is unavailable",
	}})
	return true
}

func (h metadataHandler) requirePermissionChecker(w http.ResponseWriter) bool {
	if h.permissions != nil {
		return false
	}
	writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{
		Code:    "service_unavailable",
		Message: "permission checker is unavailable",
	}})
	return true
}

func (h metadataHandler) currentUser(w http.ResponseWriter, r *http.Request) (auth.User, bool) {
	if h.requirePermissionChecker(w) {
		return auth.User{}, false
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return auth.User{}, false
	}
	return user, true
}

func (h metadataHandler) canReadEntity(ctx context.Context, user auth.User, entity string) (bool, error) {
	err := h.permissions.Can(ctx, permissions.Request{
		Actor:  permissions.Actor{UserID: user.ID, Administrator: user.Administrator},
		Entity: entity,
		Action: permissions.ActionRead,
	})
	if err == nil {
		return true, nil
	}
	if permissions.IsDenied(err) {
		return false, nil
	}
	return false, err
}

func (h metadataHandler) visibleAppNames(ctx context.Context, user auth.User, entities []db.MetadataEntity) (map[string]bool, error) {
	readable, err := h.readableEntities(ctx, user, entities)
	if err != nil {
		return nil, err
	}
	visible := map[string]bool{}
	for _, entity := range readable {
		visible[entity.App.Name] = true
	}
	return visible, nil
}

func (h metadataHandler) readableEntities(ctx context.Context, user auth.User, entities []db.MetadataEntity) ([]db.MetadataEntity, error) {
	candidates := make([]db.MetadataEntity, 0, len(entities))
	resources := make([]dygo.Resource, 0, len(entities))
	for _, entity := range entities {
		if entity.RouteSlug() == "" || entity.IsPrivate {
			continue
		}
		candidates = append(candidates, entity)
		resources = append(resources, dygo.Resource{Kind: dygo.ResourceEntity, Name: entity.RouteSlug()})
	}
	allowed, err := canReadMany(ctx, h.permissions, user, resources)
	if err != nil {
		return nil, err
	}
	filtered := candidates[:0]
	for i, entity := range candidates {
		if allowed[i] {
			filtered = append(filtered, entity)
		}
	}
	return filtered, nil
}

// Keep custom permission checkers supported while the database checker batches reads.
func canReadMany(ctx context.Context, checker PermissionChecker, user auth.User, resources []dygo.Resource) ([]bool, error) {
	actor := dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator}
	if batch, ok := checker.(interface {
		CheckReadMany(context.Context, dygo.Actor, []dygo.Resource) ([]bool, error)
	}); ok {
		return batch.CheckReadMany(ctx, actor, resources)
	}
	allowed := make([]bool, len(resources))
	for i, resource := range resources {
		var err error
		if resource.Kind == dygo.ResourceEntity && resource.App == "" {
			err = checker.Can(ctx, permissions.Request{Actor: actor, Entity: resource.Name, Action: permissions.ActionRead})
		} else {
			err = checker.Authorize(ctx, dygo.PermissionRequest{Actor: actor, Resource: resource, Action: dygo.ActionRead})
		}
		if permissions.IsDenied(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		allowed[i] = true
	}
	return allowed, nil
}

func writeAPIError(w http.ResponseWriter, err error, detailKey string, detailValue string) {
	if db.IsMetadataNotFound(err) {
		details := map[string]any{}
		if detailKey != "" {
			details[detailKey] = detailValue
		}
		writeErrorEnvelope(w, http.StatusNotFound, "not_found", detailKey+" not found", details)
		return
	}
	writeErrorEnvelope(w, http.StatusInternalServerError, "internal_error", "metadata query failed", nil)
}

type recordHandler struct {
	files       dygo.FileData
	store       RecordStore
	activity    ActivityStore
	metadata    MetadataStore
	permissions PermissionChecker
	actions     EntityActionExecutor
}

type recordEntityMetaContextKey struct{}

func registerRecordRoutes(router chi.Router, opts Options) {
	handler := recordHandler{
		store: opts.Records, activity: opts.Activity, metadata: opts.Metadata,
		permissions: opts.Permissions, actions: opts.EntityActions, files: opts.Files,
	}
	if reader, ok := opts.Metadata.(db.MetadataReader); ok {
		handler.metadata = reader.ForRecords()
	}
	router.Route("/records/{entity}", func(records chi.Router) {
		records.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(recordsecret.WithOperation(r.Context())))
			})
		})
		records.Use(handler.resolveEntity)
		records.Get("/", handler.listRecords)
		records.Get("/export", handler.exportRecords)
		records.Get("/tree/{operation}", handler.treeRecords)
		records.Post("/", handler.createRecord)
		records.Post("/actions/{action}", handler.executeAction)
		records.Get("/{id}/secret-status", handler.secretStatus)
		records.Get("/{id}/activity", handler.listRecordActivity)
		records.Post("/{id}/activity", handler.addRecordComment)
		records.Get("/name/{name}", handler.getRecordByName)
		records.Get("/single", handler.getSingleRecord)
		records.Get("/{id}", handler.getRecord)
		records.Patch("/single", handler.updateSingleRecord)
		records.Patch("/{id}", handler.updateRecord)
		records.Delete("/{id}", handler.deleteRecord)
	})
}

func (h recordHandler) resolveEntity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.metadata == nil {
			next.ServeHTTP(w, r)
			return
		}
		meta, err := h.metadata.GetEntityMeta(r.Context(), chi.URLParam(r, "entity"))
		if err != nil {
			writeAPIError(w, err, "entity", chi.URLParam(r, "entity"))
			return
		}
		ctx := context.WithValue(r.Context(), recordEntityMetaContextKey{}, meta)
		if meta.IsPrivate {
			writeErrorEnvelope(w, http.StatusForbidden, "forbidden", "private Entity", nil)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func recordEntityMeta(ctx context.Context) (db.MetadataEntityMeta, bool) {
	meta, ok := ctx.Value(recordEntityMetaContextKey{}).(db.MetadataEntityMeta)
	return meta, ok
}

func (h recordHandler) executeAction(w http.ResponseWriter, r *http.Request) {
	if h.actions == nil {
		writeErrorEnvelope(w, http.StatusServiceUnavailable, "service_unavailable", "Entity action service is unavailable", nil)
		return
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return
	}
	request, err := decodeEntityActionRequest(r)
	if err != nil {
		writeEntityActionError(w, err)
		return
	}
	result, err := h.actions.Execute(
		r.Context(),
		chi.URLParam(r, "entity"),
		chi.URLParam(r, "action"),
		dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator},
		request.Records,
		request.Input,
	)
	if err != nil {
		writeEntityActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: result})
}

type entityActionRequest struct {
	Records []int64         `json:"records"`
	Input   json.RawMessage `json:"input"`
}

func decodeEntityActionRequest(r *http.Request) (entityActionRequest, error) {
	var request entityActionRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		if errors.Is(err, io.EOF) {
			return request, dygo.ActionError{Code: "invalid_request", Message: "request body is required"}
		}
		return request, dygo.ActionError{Code: "invalid_request", Message: "request body must be valid JSON"}
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return request, dygo.ActionError{Code: "invalid_request", Message: "request body must contain one JSON object"}
	}
	if len(request.Input) == 0 {
		request.Input = json.RawMessage(`{}`)
	}
	return request, nil
}

func writeEntityActionError(w http.ResponseWriter, err error) {
	writeActionError(w, err, "Entity action failed")
}

func writeActionError(w http.ResponseWriter, err error, fallback string) {
	var permissionErr permissions.Error
	if errors.As(err, &permissionErr) {
		writePermissionError(w, err)
		return
	}
	var recordErr db.RecordError
	var publicRecordErr dygo.RecordError
	if errors.As(err, &recordErr) || errors.As(err, &publicRecordErr) {
		writeRecordError(w, err)
		return
	}
	if db.IsMetadataNotFound(err) {
		writeErrorEnvelope(w, http.StatusNotFound, "not_found", "Entity not found", nil)
		return
	}
	var actionErr dygo.ActionError
	if !errors.As(err, &actionErr) {
		writeErrorEnvelope(w, http.StatusInternalServerError, "internal_error", fallback, nil)
		return
	}
	status := http.StatusInternalServerError
	switch actionErr.Code {
	case "invalid_request":
		status = http.StatusBadRequest
	case "validation_error":
		status = http.StatusUnprocessableEntity
	case "not_found":
		status = http.StatusNotFound
	case "constraint_violation", "conflict":
		status = http.StatusConflict
	case "permission_denied":
		status = http.StatusForbidden
	case "internal_error":
		actionErr.Message = fallback
		actionErr.Details = nil
	}
	writeErrorEnvelope(w, status, actionErr.Code, actionErr.Message, actionErr.Details)
}

func (h recordHandler) listRecords(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	entity := chi.URLParam(r, "entity")
	if !h.authorize(w, r, entity, permissions.ActionRead, 0) {
		return
	}
	params, err := recordListParams(r)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	store, err := h.storeFor(r, entity, permissions.ActionRead)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	result, err := store.ListRecords(r.Context(), entity, params)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, listEnvelope{
		Data: result.Records,
		Meta: recordListMeta{Limit: result.Limit, Offset: result.Offset, Count: result.Count, Total: result.Total},
	})
}

func (h recordHandler) getRecord(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	entity := chi.URLParam(r, "entity")
	id, err := recordIDParam(entity, chi.URLParam(r, "id"))
	if err != nil {
		writeRecordError(w, err)
		return
	}
	if !h.authorize(w, r, entity, permissions.ActionRead, id) {
		return
	}
	store, err := h.storeFor(r, entity, permissions.ActionRead)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	record, err := store.GetRecord(r.Context(), entity, id)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: record})
}

func (h recordHandler) getRecordByName(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	entity := chi.URLParam(r, "entity")
	if !h.authorize(w, r, entity, permissions.ActionRead, 0) {
		return
	}
	name, err := url.PathUnescape(chi.URLParam(r, "name"))
	if err != nil {
		writeRecordError(w, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "record name must be URL encoded", Details: map[string]any{"entity": entity}, Err: err})
		return
	}
	if strings.TrimSpace(name) == "" {
		writeRecordError(w, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "record name is required", Details: map[string]any{"entity": entity}})
		return
	}
	rawName, err := json.Marshal(name)
	if err != nil {
		writeRecordError(w, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "record name must be valid JSON", Details: map[string]any{"entity": entity, "name": name}, Err: err})
		return
	}
	store, err := h.storeFor(r, entity, permissions.ActionRead)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	record, err := store.FindRecord(r.Context(), entity, db.RecordInput{"name": rawName})
	if err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: record})
}

func (h recordHandler) getSingleRecord(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	entity := chi.URLParam(r, "entity")
	if !h.authorize(w, r, entity, permissions.ActionRead, 0) {
		return
	}
	store, err := h.storeFor(r, entity, permissions.ActionRead)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	record, err := store.GetSingleRecord(r.Context(), entity)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: record})
}

func (h recordHandler) createRecord(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	entity := chi.URLParam(r, "entity")
	if !h.authorize(w, r, entity, permissions.ActionCreate, 0) {
		return
	}
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType == "multipart/form-data" {
		h.createWithAttachments(w, r)
		return
	}
	input, err := decodeRecordInput(r)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	if meta, ok := recordEntityMeta(r.Context()); ok {
		if err := filedata.ValidateCreateInput(meta, dygo.RecordInput(input)); err != nil {
			writeFileError(w, err)
			return
		}
	}
	store, err := h.storeFor(r, entity, permissions.ActionCreate)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	record, err := store.CreateRecord(activityRequestContext(r), entity, input)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dataEnvelope{Data: record})
}

func (h recordHandler) updateRecord(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	entity := chi.URLParam(r, "entity")
	id, err := recordIDParam(entity, chi.URLParam(r, "id"))
	if err != nil {
		writeRecordError(w, err)
		return
	}
	if !h.authorize(w, r, entity, permissions.ActionUpdate, id) {
		return
	}
	input, err := decodeRecordInput(r)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	store, err := h.storeFor(r, entity, permissions.ActionUpdate)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	record, err := store.UpdateRecord(activityRequestContext(r), entity, id, input)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: record})
}

func (h recordHandler) updateSingleRecord(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	entity := chi.URLParam(r, "entity")
	if !h.authorize(w, r, entity, permissions.ActionUpdate, 0) {
		return
	}
	input, err := decodeRecordInput(r)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	store, err := h.storeFor(r, entity, permissions.ActionUpdate)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	record, err := store.UpdateSingleRecord(activityRequestContext(r), entity, input)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: record})
}

func (h recordHandler) deleteRecord(w http.ResponseWriter, r *http.Request) {
	if h.requireStore(w) {
		return
	}
	entity := chi.URLParam(r, "entity")
	id, err := recordIDParam(entity, chi.URLParam(r, "id"))
	if err != nil {
		writeRecordError(w, err)
		return
	}
	if !h.authorize(w, r, entity, permissions.ActionDelete, id) {
		return
	}
	store, err := h.storeFor(r, entity, permissions.ActionDelete)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	if err := store.DeleteRecord(activityRequestContext(r), entity, id); err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dataEnvelope{Data: map[string]any{"deleted": true}})
}

func (h recordHandler) listRecordActivity(w http.ResponseWriter, r *http.Request) {
	entity := chi.URLParam(r, "entity")
	id, err := recordIDParam(entity, chi.URLParam(r, "id"))
	if err != nil {
		writeRecordError(w, err)
		return
	}
	if !h.authorize(w, r, entity, permissions.ActionRead, id) {
		return
	}
	if h.store != nil {
		store, err := h.storeFor(r, entity, permissions.ActionRead)
		if err != nil {
			writePermissionError(w, err)
			return
		}
		if _, err := store.GetRecord(activityRequestContext(r), entity, id); err != nil {
			writeRecordError(w, err)
			return
		}
	}
	if h.requireActivityStore(w) {
		return
	}
	params, err := recordActivityParams(r)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	result, err := h.activity.ListRecordActivity(r.Context(), entity, id, params)
	if err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, listEnvelope{
		Data: result.Activities,
		Meta: recordListMeta{Limit: result.Limit, Offset: result.Offset, Count: result.Count},
	})
}

func (h recordHandler) addRecordComment(w http.ResponseWriter, r *http.Request) {
	entity := chi.URLParam(r, "entity")
	id, err := recordIDParam(entity, chi.URLParam(r, "id"))
	if err != nil {
		writeRecordError(w, err)
		return
	}
	if !h.authorize(w, r, entity, permissions.ActionUpdate, id) {
		return
	}
	if h.requireStore(w) {
		return
	}
	store, err := h.storeFor(r, entity, permissions.ActionUpdate)
	if err != nil {
		writePermissionError(w, err)
		return
	}
	if _, err := store.GetRecord(activityRequestContext(r), entity, id); err != nil {
		writeRecordError(w, err)
		return
	}
	if h.requireActivityStore(w) {
		return
	}
	comments, ok := h.activity.(ActivityCommentStore)
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{Code: "service_unavailable", Message: "activity comments are unavailable"}})
		return
	}
	var request struct {
		Message string `json:"message"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeRecordError(w, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "request body must be valid JSON", Err: err})
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeRecordError(w, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "request body must contain one JSON object", Err: err})
		return
	}
	if strings.TrimSpace(request.Message) == "" {
		writeRecordError(w, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "comment message is required"})
		return
	}
	if err := comments.AddComment(activityRequestContext(r), entity, id, request.Message); err != nil {
		writeRecordError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, dataEnvelope{Data: map[string]any{"created": true}})
}

func (h recordHandler) requireStore(w http.ResponseWriter) bool {
	if h.store != nil {
		return false
	}
	writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{
		Code:    "service_unavailable",
		Message: "record store is unavailable",
	}})
	return true
}

func (h recordHandler) requireActivityStore(w http.ResponseWriter) bool {
	if h.activity != nil {
		return false
	}
	writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{
		Code:    "service_unavailable",
		Message: "activity store is unavailable",
	}})
	return true
}

func (h recordHandler) authorize(w http.ResponseWriter, r *http.Request, entity string, action permissions.Action, recordID int64) bool {
	if h.permissions == nil {
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope{Error: apiError{
			Code:    "service_unavailable",
			Message: "permission checker is unavailable",
		}})
		return false
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok {
		writeAuthError(w, auth.Error{Code: auth.ErrorUnauthenticated, Message: "authentication required"})
		return false
	}
	if h.metadata == nil {
		if _, concrete := h.store.(db.RecordStore); concrete {
			writePermissionError(w, permissions.Error{Code: permissions.ErrorInternal, Message: "record metadata is unavailable"})
			return false
		}
		err := h.permissions.Can(r.Context(), permissions.Request{
			Actor:    permissions.Actor{UserID: user.ID, Administrator: user.Administrator},
			Entity:   entity,
			Action:   action,
			RecordID: recordID,
		})
		if err != nil {
			writePermissionError(w, err)
			return false
		}
		return true
	}
	meta, ok := recordEntityMeta(r.Context())
	if !ok {
		writePermissionError(w, permissions.Error{Code: permissions.ErrorInternal, Message: "record metadata is unavailable"})
		return false
	}
	err := h.permissions.Authorize(r.Context(), dygo.PermissionRequest{
		Actor:    dygo.Actor{UserID: user.ID, Email: user.Email, Administrator: user.Administrator},
		Resource: dygo.Resource{Kind: dygo.ResourceEntity, App: meta.App.Name, Name: meta.Key},
		Action:   dygo.Action(action),
	})
	if err != nil {
		writePermissionError(w, err)
		return false
	}
	return true
}

func (h recordHandler) storeFor(r *http.Request, entity string, action permissions.Action) (RecordStore, error) {
	store, ok := h.store.(db.RecordStore)
	if !ok {
		return h.store, nil
	}
	meta, resolved := recordEntityMeta(r.Context())
	if _, concrete := h.metadata.(db.MetadataReader); concrete && resolved && r.Method == http.MethodGet {
		var err error
		store, err = store.WithReadMetadata(r.Context(), meta)
		if err != nil {
			return nil, err
		}
	}
	user, ok := CurrentUserFromContext(r.Context())
	if !ok || user.Administrator {
		return store, nil
	}
	scoper, ok := h.permissions.(interface {
		RecordScope(context.Context, permissions.Request) (permissions.Scope, error)
	})
	if !ok {
		return nil, permissions.Error{Code: permissions.ErrorInternal, Message: "permission scope is unavailable"}
	}
	if !resolved {
		return nil, permissions.Error{Code: permissions.ErrorInternal, Message: "record metadata is unavailable"}
	}
	actor := permissions.Actor{UserID: user.ID, Email: user.Email}
	resource := permissions.Resource{Kind: permissions.ResourceEntity, App: meta.App.Name, Name: meta.Key}
	scope, err := scoper.RecordScope(r.Context(), permissions.Request{Actor: actor, Resource: resource, Action: action})
	if err != nil {
		return nil, err
	}
	store = store.WithScope(db.RecordScope{Where: scope.Where, Args: scope.Args, FieldRead: scope.FieldRead, FieldWrite: scope.FieldWrite})
	store = store.WithFetchReadScopeResolver(permissions.RecordReadScopeResolver(actor))
	if action != permissions.ActionRead && meta.Tree != nil {
		read, err := scoper.RecordScope(r.Context(), permissions.Request{Actor: actor, Resource: resource, Action: permissions.ActionRead})
		if err != nil {
			return nil, err
		}
		store = store.WithTreeReadScope(db.RecordScope{Where: read.Where, Args: read.Args, FieldRead: read.FieldRead})
	}
	return store, nil
}

func activityRequestContext(r *http.Request) context.Context {
	ctx := db.WithActivitySource(r.Context(), db.ActivitySourceAPI)
	if user, ok := CurrentUserFromContext(r.Context()); ok {
		ctx = db.WithActivityActor(ctx, user.ID, user.Email, user.Administrator)
	}
	return ctx
}

func recordListParams(r *http.Request) (db.RecordListParams, error) {
	params, err := recordquery.FromValues(r.URL.Query())
	if err != nil {
		return db.RecordListParams{}, recordQueryHTTPError(err)
	}
	return params, nil
}

func recordActivityParams(r *http.Request) (db.RecordListParams, error) {
	params, err := recordquery.PaginationFromValues(r.URL.Query())
	if err != nil {
		return db.RecordListParams{}, recordQueryHTTPError(err)
	}
	return params, nil
}

func recordQueryHTTPError(err error) error {
	var queryErr recordquery.Error
	if errors.As(err, &queryErr) {
		return db.RecordError{Code: db.RecordErrorInvalidRequest, Message: queryErr.Message, Details: queryErr.Details, Err: queryErr.Err}
	}
	return db.RecordError{Code: db.RecordErrorInvalidRequest, Message: err.Error(), Err: err}
}

func recordIDParam(entity string, raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "record id must be a positive integer", Details: map[string]any{"entity": entity, "id": raw}, Err: err}
	}
	return id, nil
}

func decodeRecordInput(r *http.Request) (db.RecordInput, error) {
	var envelope struct {
		Data db.RecordInput `json:"data"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "request body is required"}
		}
		return nil, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "request body must be valid JSON", Err: err}
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "request body must contain one JSON object", Err: err}
	}
	if envelope.Data == nil {
		return nil, db.RecordError{Code: db.RecordErrorInvalidRequest, Message: "request data is required"}
	}
	return envelope.Data, nil
}

func writePermissionError(w http.ResponseWriter, err error) {
	var permissionErr permissions.Error
	if !errors.As(err, &permissionErr) {
		writeErrorEnvelope(w, http.StatusInternalServerError, "internal_error", "permission check failed", nil)
		return
	}
	status := http.StatusInternalServerError
	code := permissionErr.Code
	message := permissionErr.Message
	details := permissionErr.Details
	var dialog *dygo.Dialog
	switch permissionErr.Code {
	case permissions.ErrorInvalidRequest:
		status = http.StatusBadRequest
	case permissions.ErrorDenied:
		status = http.StatusForbidden
		code = "forbidden"
		dialog = &dygo.Dialog{
			Title:   "Access denied",
			Content: "You do not have permission to access this resource.",
			Type:    dygo.DialogWarning,
		}
	case permissions.ErrorInternal:
		status = http.StatusInternalServerError
		code = "internal_error"
		message = "permission check failed"
		details = nil
	}
	writeJSON(w, status, errorEnvelope{Error: apiError{
		Code:    code,
		Message: message,
		Details: details,
		Dialog:  dialog,
	}})
}

func writeRecordError(w http.ResponseWriter, err error) {
	var recordErr db.RecordError
	if !errors.As(err, &recordErr) {
		var public dygo.RecordError
		if !errors.As(err, &public) {
			writeErrorEnvelope(w, http.StatusInternalServerError, "internal_error", "record request failed", nil)
			return
		}
		recordErr = db.RecordError{Code: public.Code, Message: public.Message, Details: public.Details}
	}
	status := http.StatusInternalServerError
	message := recordErr.Message
	details := recordErr.Details
	switch recordErr.Code {
	case db.RecordErrorInvalidRequest:
		status = http.StatusBadRequest
	case db.RecordErrorValidation:
		status = http.StatusUnprocessableEntity
	case db.RecordErrorNotFound:
		status = http.StatusNotFound
	case db.RecordErrorConstraintViolation, db.RecordErrorSchemaNotReady:
		status = http.StatusConflict
	case db.RecordErrorPermissionDenied:
		status = http.StatusForbidden
	case dygo.RecordErrorUnavailable:
		status = http.StatusServiceUnavailable
	case db.RecordErrorInternal:
		status = http.StatusInternalServerError
		message = "record request failed"
		details = nil
	}
	writeErrorEnvelope(w, status, recordErr.Code, message, details)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
