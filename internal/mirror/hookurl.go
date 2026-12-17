package mirror

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"copilot-bridge/internal/sshconfig"
	"copilot-bridge/internal/workspaces"
)

// hookWorkspace resolves the workspace a hook event belongs to: the machine
// from the request's source IP (loopback and any address bound to a local
// interface are the local machine; any other IP is matched against the ssh
// client config by forward-resolving every HostName and comparing the
// addresses — the same config VS Code uses for its ssh-remote workspaces),
// then the workspace whose root path equals the payload's cwd on that
// machine. matched is false when nothing qualifies (an
// empty cwd, an unreadable ssh config, or a path outside every known
// workspace).
//
// The workspace is NOT resolved to a live window here: the shutdown
// planner only needs the URI to end a session when its window closes, and
// the window probe is deferred to whoever actually needs it.
func (m *Mirror) hookWorkspace(r *http.Request, cwd string) (workspaces.Workspace, bool) {
	peer := firstHeaderValue(r.Header.Get("X-Forwarded-For"))
	if peer == "" {
		peer = r.RemoteAddr
	}
	peerIP := peer
	if h, _, err := net.SplitHostPort(peer); err == nil {
		peerIP = h
	}
	remoteHost := ""
	ip := net.ParseIP(peerIP)
	if ip != nil && !ip.IsLoopback() && !IsLocalIP(ip) {
		if h, ok := m.matchSSHHostByIP(r.Context(), peerIP); ok {
			remoteHost = h
		}
	}
	ws, ok := matchWorkspace(m.knownWorkspaces(), remoteHost, cwd)
	if !ok {
		m.log.Info("hook: mirror url (no workspace match)", "peer", peer, "host", remoteHost, "cwd", cwd)
		return workspaces.Workspace{}, false
	}
	m.log.Info("hook: mirror url", "peer", peer, "host", remoteHost, "uri", ws.URI)
	return ws, true
}

func IsLocalIP(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}

	for _, addr := range addrs {
		var localIP net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			localIP = v.IP
		case *net.IPAddr:
			localIP = v.IP
		}

		if localIP != nil && localIP.Equal(ip) {
			return true
		}
	}
	return false
}

// hookMirrorURL resolves the workspace a hook event belongs to and formats
// the mirror URL the /api/hook response carries, so the caller can point
// the user straight at it:
//
//	<scheme>://<site>?ws=<workspace URI>
//
// When no workspace matches, the default mirror page (no ws=) is returned.
// handleHook resolves ONCE and formats with mirrorURLFor — the resolution
// touches DNS and the ssh config, so it must not run twice per event.
func (m *Mirror) hookMirrorURL(r *http.Request, cwd string) string {
	ws, ok := m.hookWorkspace(r, cwd)
	return mirrorURLFor(r, ws, ok)
}

// mirrorURLFor formats the /api/hook mirror URL from an already resolved
// workspace (see hookWorkspace).
func mirrorURLFor(r *http.Request, ws workspaces.Workspace, matched bool) string {
	base := requestBase(r)
	if !matched {
		return base + "/"
	}
	return base + "/?ws=" + url.QueryEscape(ws.URI)
}

// requestBase returns the scheme://host the request arrived on
// (X-Forwarded-Proto / X-Forwarded-Host when present, else the TLS state
// and r.Host), so a request behind a reverse proxy keeps its own URL.
func requestBase(r *http.Request) string {
	scheme := "http"
	if p := firstHeaderValue(r.Header.Get("X-Forwarded-Proto")); p != "" {
		scheme = p
	} else if r.TLS != nil {
		scheme = "https"
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	return scheme + "://" + host
}

// resolveIP resolves a host name to its addresses. Lookups inherit the
// request context, so they end when the client disconnects. It is a package
// variable so tests can stub it (a real lookup depends on the machine's
// DNS, which tests must not touch).
var resolveIP = net.DefaultResolver.LookupIP

// matchSSHHostByIP identifies the machine a hook request came from by
// forward-resolving every HostName of the ssh client config and comparing
// the resulting addresses with the request's source IP (a HostName that is
// itself a literal IP is compared without resolving). The reverse way
// around — PTR records of the source IP — is deliberately NOT used: LAN
// machines rarely have them, while the config names resolve through the
// same DNS the ssh client itself uses. The ssh config is loaded fresh on
// every hook event (events are rare and the file is small). An unreadable
// or missing config means no match (the caller falls back to the local
// machine); names whose resolution fails simply don't match.
func (m *Mirror) matchSSHHostByIP(ctx context.Context, ip string) (string, bool) {
	if m.sshConfigPath == "" {
		return "", false
	}
	cfg, err := sshconfig.Load(m.sshConfigPath)
	if err != nil {
		m.log.Warn("hook: ssh config unreadable", "path", m.sshConfigPath, "err", err)
		return "", false
	}
	peer := net.ParseIP(ip)
	if peer == nil {
		return "", false
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan lookupResult, len(cfg.Entries))

	var wg sync.WaitGroup
	for _, entry := range cfg.Entries {
		if entry.HostName == "" {
			continue
		}
		wg.Go(func() {
			m.log.Debug("send query", "hostname", entry.HostName)
			ips, err := resolveIP(ctx, "ip", entry.HostName)
			ch <- lookupResult{entry.Host, entry.HostName, ips, err}
		})
	}
	go func() {
		wg.Wait()
		close(ch)
	}()
	for re := range ch {
		if re.err != nil {
			m.log.Warn("failed to lookup hostname", "hostname", re.hostname, "err", re.err)
			continue
		}
		if slices.ContainsFunc(re.ips, peer.Equal) {
			m.log.Debug("matched hostname", "hostname", re.hostname, "ip", peer)
			return re.host, true
		}
		m.log.Debug("unmatched host", "hostname", re.hostname, "ip", peer)
	}

	return "", false
}

type lookupResult struct {
	host     string
	hostname string
	ips      []net.IP
	err      error
}

// knownWorkspaces returns the in-memory workspace list (the hot-reloaded
// storage.json snapshot), falling back to a fresh read when the store is
// nil (the initial load failed).
func (m *Mirror) knownWorkspaces() []workspaces.Workspace {
	if m.wsStore != nil {
		return m.wsStore.Load()
	}
	known, err := workspaces.List(m.storagePath)
	if err != nil {
		m.log.Warn("hook: workspace list failed", "err", err)
		return nil
	}
	return known
}

// matchWorkspace finds the workspace whose root path equals cwd on the
// given machine. host == "" means the local machine: only local
// workspaces qualify. A non-empty host means that remote machine: only
// its remote workspaces qualify (a remote cwd can never be a local path).
// The path match is exact and case-insensitive (Windows drive letters).
func matchWorkspace(known []workspaces.Workspace, host, cwd string) (workspaces.Workspace, bool) {
	if cwd == "" {
		return workspaces.Workspace{}, false
	}
	for _, ws := range known {
		switch {
		case host == "":
			if ws.Remote != "" {
				continue
			}
		default:
			if strings.TrimPrefix(ws.Remote, "ssh-remote+") != host {
				continue
			}
		}
		if strings.EqualFold(ws.Path, cwd) {
			return ws, true
		}
	}
	return workspaces.Workspace{}, false
}

// firstHeaderValue returns the first comma-separated value of a
// multi-valued header ("" when the header is empty).
func firstHeaderValue(v string) string {
	if i := strings.IndexByte(v, ','); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}
