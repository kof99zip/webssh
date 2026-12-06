package main

import (
	"embed"
	"flag"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed web
var webFiles embed.FS

//go:embed VERSION
var versionRaw string

var version = strings.TrimSpace(versionRaw)

var startTime = time.Now()

type App struct {
	DataDir string
	store   *Store
	hub     *Hub
	auth    *Auth
	known   *KnownHosts
	pool    *Pool
	stats   *statsCache
	refuse  bool
}

func main() {
	bind := flag.String("bind", envOr("WEBSSH_BIND", "127.0.0.1"), "listen IP (default loopback; put a tunnel in front)")
	port := flag.Int("port", envIntOr("WEBSSH_PORT", 8080), "listen port")
	addrFlag := flag.String("addr", os.Getenv("WEBSSH_ADDR"), "full listen address host:port, overrides -bind/-port")
	dataDir := flag.String("data", envOr("WEBSSH_DATA", "data"), "data directory")
	refuse := flag.Bool("strict-hostkey", true, "refuse connections when a stored host key changes")
	flag.Parse()

	addr := *addrFlag
	if addr == "" {
		addr = net.JoinHostPort(*bind, strconv.Itoa(*port))
	}
	if *bind == "" {
		log.Fatal("-bind 不能为空（要监听所有地址请显式写 0.0.0.0）")
	}
	if *port < 1 || *port > 65535 {
		log.Fatalf("端口 %d 超出范围 1-65535", *port)
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		log.Fatalf("监听地址无效 %q: %v", addr, err)
	}

	abs, err := filepath.Abs(*dataDir)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		log.Fatal(err)
	}

	app := &App{DataDir: abs, refuse: *refuse, stats: newStatsCache()}
	if err := app.Init(); err != nil {
		log.Fatalf("init: %v", err)
	}

	mux := http.NewServeMux()
	app.Routes(mux)

	sub, err := fs.Sub(webFiles, "web")
	if err != nil {
		log.Fatal(err)
	}
	var webHandler http.Handler = http.FileServer(http.FS(sub))
	// WEBSSH_WEB_DIR: serve UI files straight from disk. Edit web/app.js,
	// refresh the browser — no rebuild, no restart. Empty = embedded assets.
	if wd := strings.TrimSpace(os.Getenv("WEBSSH_WEB_DIR")); wd != "" {
		if _, err := os.Stat(filepath.Join(wd, "index.html")); err != nil {
			log.Fatalf("WEBSSH_WEB_DIR=%s: %v (目录需包含 index.html)", wd, err)
		}
		absWeb, err := filepath.Abs(wd)
		if err != nil {
			log.Fatal(err)
		}
		webHandler = http.FileServer(http.Dir(absWeb))
		log.Printf("web assets served from disk: %s", absWeb)
	}
	mux.Handle("/", noCache(webHandler))

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
		// deliberately no WriteTimeout: terminal sockets are long-lived
	}

	go func() {
		log.Printf("webssh %s listening on http://%s (data: %s)", version, addr, abs)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	<-ch
	log.Println("shutting down")
	app.hub.CloseAll()
	srv.Close()
}

// envOr returns the env value or a fallback, so every flag has a 12-factor twin.
func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// envIntOr parses an int env var, ignoring junk instead of failing startup.
func envIntOr(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

func noCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// UI files must never be cached: a stale app.js makes fixed bugs look unfixed.
		if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") ||
			strings.HasSuffix(r.URL.Path, ".js") || strings.HasSuffix(r.URL.Path, ".css") {
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		}
		h.ServeHTTP(w, r)
	})
}

func (a *App) Init() error {
	key, err := loadMasterKey(filepath.Join(a.DataDir, "master.key"))
	if err != nil {
		return err
	}
	if a.auth, err = OpenAuth(filepath.Join(a.DataDir, "auth.json"), key); err != nil {
		return err
	}
	if a.store, err = OpenStore(filepath.Join(a.DataDir, "store.json"), key); err != nil {
		return err
	}
	if a.known, err = OpenKnownHosts(filepath.Join(a.DataDir, "known_hosts.json")); err != nil {
		return err
	}
	a.hub = NewHub(a.store)
	a.hub.known = a.known
	a.hub.refuse = a.refuse
	a.pool = NewPool(a.store, a.known, a.refuse)
	return nil
}

func (a *App) Routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("POST /api/logout", a.handleLogout)
	mux.HandleFunc("GET /api/me", a.handleMe)
	mux.HandleFunc("POST /api/account", a.wrap(a.handleAccount))
	mux.HandleFunc("POST /api/password", a.wrap(a.handlePassword))

	mux.HandleFunc("GET /api/bootstrap", a.wrap(a.handleBootstrap))
	mux.HandleFunc("GET /api/hosts", a.wrap(a.handleHosts))
	mux.HandleFunc("POST /api/hosts", a.wrap(a.handleHostSave))
	mux.HandleFunc("GET /api/hosts/delete", a.wrap(a.handleHostDelete))
	mux.HandleFunc("POST /api/hosts/test", a.wrap(a.handleHostTest))
	mux.HandleFunc("POST /api/groups/add", a.wrap(a.handleGroupAdd))
	mux.HandleFunc("POST /api/groups/rename", a.wrap(a.handleGroupRename))
	mux.HandleFunc("GET /api/groups/delete", a.wrap(a.handleGroupDelete))
	mux.HandleFunc("GET /api/keys", a.wrap(a.handleKeys))
	mux.HandleFunc("POST /api/keys", a.wrap(a.handleKeySave))
	mux.HandleFunc("POST /api/keys/generate", a.wrap(a.handleKeyGenerate))
	mux.HandleFunc("GET /api/keys/delete", a.wrap(a.handleKeyDelete))
	mux.HandleFunc("GET /api/keys/public", a.wrap(a.handleKeyPublic))

	mux.HandleFunc("GET /ws", a.handleWS)
	mux.HandleFunc("GET /api/sessions", a.wrap(a.handleSessions))
	mux.HandleFunc("POST /api/sessions/close", a.wrap(a.handleSessionClose))

	mux.HandleFunc("GET /api/files", a.wrap(a.handleFileList))
	mux.HandleFunc("GET /api/files/stat", a.wrap(a.handleFileStat))
	mux.HandleFunc("POST /api/files/mkdir", a.wrap(a.handleMkdir))
	mux.HandleFunc("POST /api/files/rename", a.wrap(a.handleRename))
	mux.HandleFunc("POST /api/files/delete", a.wrap(a.handleDeleteFile))
	mux.HandleFunc("POST /api/files/chmod", a.wrap(a.handleChmod))
	mux.HandleFunc("GET /api/files/read", a.wrap(a.handleFileRead))
	mux.HandleFunc("POST /api/files/write", a.wrap(a.handleFileWrite))
	mux.HandleFunc("GET /api/files/download", a.wrap(a.handleDownload))
	mux.HandleFunc("POST /api/files/upload", a.wrap(a.handleUpload))

	mux.HandleFunc("GET /api/stats", a.wrap(a.handleStats))
	mux.HandleFunc("GET /api/stats/runtime", a.wrap(a.handleRuntimeStats))
}
