package cast

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
)

const (
	defaultSSDPAddr         = "239.255.255.250:1900"
	ssdpSearchTarget        = "urn:schemas-upnp-org:device:MediaRenderer:1"
	avTransportService      = "urn:schemas-upnp-org:service:AVTransport:1"
	renderingControlSvc     = "urn:schemas-upnp-org:service:RenderingControl:1"
	maxDescriptionXMLBytes  = 1 << 20 // 1 MiB
	maxSOAPResponseBytes    = 1 << 20 // 1 MiB
	defaultDiscoverTimeout  = 2 * time.Second
	maxSSDPLocationsPerScan = 64
	maxCachedDevices        = 128
)

var (
	ErrInvalidDeviceURL   = errors.New("cast: invalid or disallowed device url")
	ErrDeviceNotFound     = errors.New("cast: device not found")
	ErrUnsupportedMedia   = errors.New("cast: device does not expose AVTransport service")
	ErrNoVolumeControl    = errors.New("cast: device does not expose RenderingControl service")
	ErrDeviceLimitReached = errors.New("cast: maximum cached devices limit reached")
)

// Options configures a DLNA Manager.
type Options struct {
	// AllowLoopback permits 127.0.0.0/8, ::1, and localhost device URLs (intended for tests only).
	AllowLoopback bool
}

// Device represents a discovered or manually added DLNA/UPnP MediaRenderer.
type Device struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Manufacturer        string `json:"manufacturer,omitempty"`
	Model               string `json:"model,omitempty"`
	Host                string `json:"host"`
	DescriptionURL      string `json:"description_url"`
	AVTransportURL      string `json:"av_transport_url"`
	RenderingControlURL string `json:"rendering_control_url,omitempty"`
	Manual              bool   `json:"manual,omitempty"`
	LastSeen            int64  `json:"last_seen"`
}

// PlaybackStatus reports current transport and position state from a DLNA renderer.
type PlaybackStatus struct {
	DeviceID        string  `json:"device_id"`
	State           string  `json:"state"` // PLAYING, PAUSED_PLAYBACK, STOPPED, TRANSITIONING, UNKNOWN
	PositionSeconds float64 `json:"position_seconds"`
	DurationSeconds float64 `json:"duration_seconds"`
	CurrentURI      string  `json:"current_uri,omitempty"`
}

// MediaMetadata provides optional DIDL-Lite metadata for SetAVTransportURI.
type MediaMetadata struct {
	Title       string
	Artist      string
	Album       string
	ContentType string
	MediaType   string // "Video" or "Audio"
}

// Manager discovers, caches, and controls DLNA MediaRenderer devices.
type Manager struct {
	mu            sync.RWMutex
	devices       map[string]Device
	httpClient    *http.Client
	ssdpAddr      string
	allowLoopback bool
}

// NewManager creates a DLNA PlayTo casting manager with LAN-only SSRF-protected HTTP client (loopback rejected).
func NewManager() *Manager {
	return NewManagerWithOptions(Options{})
}

// NewManagerWithOptions creates a DLNA PlayTo casting manager with explicit options.
func NewManagerWithOptions(opts Options) *Manager {
	m := &Manager{
		devices:       make(map[string]Device),
		ssdpAddr:      defaultSSDPAddr,
		allowLoopback: opts.AllowLoopback,
	}
	m.httpClient = newLANOnlyHTTPClientWithOpts(10*time.Second, m.isLoopbackAllowed)
	return m
}

// SetAllowLoopbackForTest enables or disables loopback addresses for unit tests using httptest.
func (m *Manager) SetAllowLoopbackForTest(allow bool) {
	m.mu.Lock()
	m.allowLoopback = allow
	m.mu.Unlock()
}

func (m *Manager) isLoopbackAllowed() bool {
	m.mu.RLock()
	allow := m.allowLoopback
	m.mu.RUnlock()
	return allow
}

// SetHTTPClient overrides the HTTP client used for UPnP XML & SOAP requests (useful in tests).
func (m *Manager) SetHTTPClient(c *http.Client) {
	if c == nil {
		return
	}
	m.mu.Lock()
	m.httpClient = c
	m.mu.Unlock()
}

// SetSSDPAddr overrides the SSDP target address (useful in tests).
func (m *Manager) SetSSDPAddr(addr string) {
	m.mu.Lock()
	m.ssdpAddr = strings.TrimSpace(addr)
	m.mu.Unlock()
}

func (m *Manager) client() *http.Client {
	m.mu.RLock()
	c := m.httpClient
	m.mu.RUnlock()
	if c != nil {
		return c
	}
	return newLANOnlyHTTPClientWithOpts(10*time.Second, m.isLoopbackAllowed)
}

func (m *Manager) validateDeviceURL(rawURL string) error {
	return validateDeviceURLWithOpts(rawURL, m.isLoopbackAllowed())
}

// ValidateDeviceURL ensures rawURL uses http/https and resolves strictly to private LAN IPs.
// Loopback (127.0.0.0/8, ::1, localhost), public internet hosts, cloud metadata (169.254.169.254),
// link-local, unspecified, and multicast targets are rejected.
func ValidateDeviceURL(rawURL string) error {
	return validateDeviceURLWithOpts(rawURL, false)
}

func validateDeviceURLWithOpts(rawURL string, allowLoopback bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("%w: empty url", ErrInvalidDeviceURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidDeviceURL, err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidDeviceURL, u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrInvalidDeviceURL)
	}

	// Reject cloud metadata, link-local, unspecified, multicast, reserved prefixes, and loopback unless explicitly allowed.
	if allowLoopback {
		if err := netutil.ValidateRemoteURL(trimmed, true); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidDeviceURL, err)
		}
	} else {
		if err := netutil.ValidateRemoteURLNoLoopback(trimmed, true); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidDeviceURL, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := resolveLANWithOpts(ctx, host, allowLoopback); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidDeviceURL, err)
	}
	return nil
}

func resolveLANOrLoopback(ctx context.Context, host string) ([]netip.Addr, error) {
	return resolveLANWithOpts(ctx, host, false)
}

func resolveLANWithOpts(ctx context.Context, host string, allowLoopback bool) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := validateLANAddr(addr, allowLoopback); err != nil {
			return nil, err
		}
		return []netip.Addr{addr.WithZone("").Unmap()}, nil
	}
	if !allowLoopback {
		lower := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
		if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
			return nil, fmt.Errorf("loopback host %q is not allowed for DLNA devices", host)
		}
	}
	ipAddrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve host %q: %w", host, err)
	}
	if len(ipAddrs) == 0 {
		return nil, fmt.Errorf("host %q resolved to no addresses", host)
	}
	out := make([]netip.Addr, 0, len(ipAddrs))
	for _, ia := range ipAddrs {
		addr, ok := netip.AddrFromSlice(ia.IP)
		if !ok {
			return nil, fmt.Errorf("invalid ip %q", ia.IP.String())
		}
		if err := validateLANAddr(addr, allowLoopback); err != nil {
			return nil, err
		}
		out = append(out, addr.WithZone("").Unmap())
	}
	return out, nil
}

func validateLANOrLoopbackAddr(addr netip.Addr) error {
	return validateLANAddr(addr, false)
}

func validateLANAddr(addr netip.Addr, allowLoopback bool) error {
	addr = addr.WithZone("").Unmap()
	if !addr.IsValid() {
		return errors.New("invalid ip address")
	}
	if addr.IsLoopback() {
		if !allowLoopback {
			return fmt.Errorf("loopback address %s is not allowed for DLNA devices", addr)
		}
		return nil
	}
	if err := netutil.ValidateIP(addr.AsSlice(), true); err != nil {
		return err
	}
	if !addr.IsPrivate() {
		return fmt.Errorf("public internet address %s is not allowed for DLNA devices", addr)
	}
	return nil
}

func newLANOnlyHTTPClient(timeout time.Duration) *http.Client {
	return newLANOnlyHTTPClientWithOpts(timeout, func() bool { return false })
}

func newLANOnlyHTTPClientWithOpts(timeout time.Duration, allowLoopbackFn func() bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			allowLB := allowLoopbackFn != nil && allowLoopbackFn()
			ips, err := resolveLANWithOpts(ctx, host, allowLB)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, dErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("unable to dial %q", addr)
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Discover sends an SSDP M-SEARCH UDP multicast for MediaRenderer devices, fetches their UPnP
// device descriptions, updates the cache, and returns all known devices.
// If UDP multicast is blocked in the runtime environment, it gracefully returns cached devices without failing.
func (m *Manager) Discover(ctx context.Context, timeout time.Duration) ([]Device, error) {
	if timeout <= 0 {
		timeout = defaultDiscoverTimeout
	}
	m.mu.RLock()
	ssdpTarget := m.ssdpAddr
	m.mu.RUnlock()
	if ssdpTarget == "" {
		ssdpTarget = defaultSSDPAddr
	}

	locations := discoverSSDPLocations(ctx, ssdpTarget, timeout)
	for _, loc := range locations {
		if ctx.Err() != nil {
			break
		}
		dev, err := m.fetchAndParseDevice(ctx, loc, false)
		if err != nil {
			continue
		}
		m.mu.Lock()
		if existing, ok := m.devices[dev.ID]; ok {
			if existing.Manual {
				dev.Manual = true
			}
			m.devices[dev.ID] = dev
		} else if len(m.devices) < maxCachedDevices {
			m.devices[dev.ID] = dev
		}
		m.mu.Unlock()
	}
	return m.Devices(), nil
}

func discoverSSDPLocations(ctx context.Context, targetAddr string, timeout time.Duration) []string {
	raddr, err := net.ResolveUDPAddr("udp4", targetAddr)
	if err != nil {
		return nil
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil
	}
	defer conn.Close()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetReadDeadline(time.Now().Add(-time.Second))
		case <-done:
		}
	}()

	mx := int(timeout.Seconds())
	if mx < 1 {
		mx = 1
	}
	if mx > 5 {
		mx = 5
	}
	msg := fmt.Sprintf(
		"M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: %d\r\nST: %s\r\n\r\n",
		targetAddr, mx, ssdpSearchTarget,
	)
	if _, err := conn.WriteToUDP([]byte(msg), raddr); err != nil {
		return nil
	}

	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetReadDeadline(deadline)

	seen := make(map[string]struct{})
	var locations []string
	buf := make([]byte, 8192)
	for {
		if ctx.Err() != nil {
			break
		}
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		if loc := parseSSDPLocation(buf[:n]); loc != "" {
			if _, ok := seen[loc]; !ok {
				seen[loc] = struct{}{}
				locations = append(locations, loc)
				if len(locations) >= maxSSDPLocationsPerScan {
					break
				}
			}
		}
	}
	return locations
}

func parseSSDPLocation(packet []byte) string {
	scanner := bufio.NewScanner(bytes.NewReader(packet))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(line[:idx]), "LOCATION") {
			return strings.TrimSpace(line[idx+1:])
		}
	}
	return ""
}

// AddManualDevice validates descriptionURL (LAN-only by default), fetches & parses the UPnP Device
// Description XML, and stores the device in the manager cache.
func (m *Manager) AddManualDevice(ctx context.Context, descriptionURL string) (Device, error) {
	dev, err := m.fetchAndParseDevice(ctx, descriptionURL, true)
	if err != nil {
		return Device{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.devices[dev.ID]; !exists && len(m.devices) >= maxCachedDevices {
		// Evict oldest non-manual device if possible, otherwise enforce cap.
		var oldestID string
		var oldestSeen int64
		for id, d := range m.devices {
			if d.Manual {
				continue
			}
			if oldestID == "" || d.LastSeen < oldestSeen {
				oldestID = id
				oldestSeen = d.LastSeen
			}
		}
		if oldestID != "" {
			delete(m.devices, oldestID)
		} else {
			return Device{}, ErrDeviceLimitReached
		}
	}
	m.devices[dev.ID] = dev
	return dev, nil
}

// Devices returns a deterministic snapshot of all cached DLNA devices.
func (m *Manager) Devices() []Device {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Device, 0, len(m.devices))
	for _, d := range m.devices {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// GetDevice returns a device by ID.
func (m *Manager) GetDevice(id string) (Device, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.devices[strings.TrimSpace(id)]
	return d, ok
}

// RemoveDevice removes a device from the cache and reports whether it existed.
func (m *Manager) RemoveDevice(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := strings.TrimSpace(id)
	if _, ok := m.devices[key]; !ok {
		return false
	}
	delete(m.devices, key)
	return true
}

type upnpRoot struct {
	URLBase string     `xml:"URLBase"`
	Device  upnpDevice `xml:"device"`
}

type upnpDevice struct {
	DeviceType   string        `xml:"deviceType"`
	FriendlyName string        `xml:"friendlyName"`
	Manufacturer string        `xml:"manufacturer"`
	ModelName    string        `xml:"modelName"`
	UDN          string        `xml:"UDN"`
	Services     []upnpService `xml:"serviceList>service"`
	Devices      []upnpDevice  `xml:"deviceList>device"`
}

type upnpService struct {
	ServiceType string `xml:"serviceType"`
	ControlURL  string `xml:"controlURL"`
}

func (m *Manager) fetchAndParseDevice(ctx context.Context, rawDescURL string, manual bool) (Device, error) {
	descURL := strings.TrimSpace(rawDescURL)
	if err := m.validateDeviceURL(descURL); err != nil {
		return Device{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, descURL, nil)
	if err != nil {
		return Device{}, fmt.Errorf("cast: build description request: %w", err)
	}
	resp, err := m.client().Do(req)
	if err != nil {
		return Device{}, fmt.Errorf("cast: fetch device description: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Device{}, fmt.Errorf("cast: device description returned HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDescriptionXMLBytes+1))
	if err != nil {
		return Device{}, fmt.Errorf("cast: read device description: %w", err)
	}
	if len(raw) > maxDescriptionXMLBytes {
		return Device{}, errors.New("cast: device description exceeds maximum size")
	}

	return parseDeviceDescriptionWithOpts(descURL, raw, manual, m.isLoopbackAllowed())
}

func sameDeviceHost(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	ha := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(a.Hostname())), ".")
	hb := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(b.Hostname())), ".")
	return ha != "" && ha == hb
}

func parseDeviceDescription(descURL string, raw []byte, manual bool) (Device, error) {
	return parseDeviceDescriptionWithOpts(descURL, raw, manual, false)
}

func parseDeviceDescriptionWithOpts(descURL string, raw []byte, manual, allowLoopback bool) (Device, error) {
	var root upnpRoot
	if err := xml.Unmarshal(raw, &root); err != nil {
		return Device{}, fmt.Errorf("cast: parse UPnP XML: %w", err)
	}

	baseStr := strings.TrimSpace(root.URLBase)
	if baseStr == "" {
		baseStr = descURL
	}
	baseURL, err := url.Parse(baseStr)
	if err != nil {
		return Device{}, fmt.Errorf("cast: invalid base url: %w", err)
	}
	parsedDesc, err := url.Parse(descURL)
	if err != nil {
		return Device{}, fmt.Errorf("cast: invalid description url: %w", err)
	}

	targetDev, avCtrl, rcCtrl := findRendererDevice(&root.Device)
	if targetDev == nil || avCtrl == "" {
		return Device{}, ErrUnsupportedMedia
	}

	avURL, err := resolveControlURL(baseURL, avCtrl)
	if err != nil {
		return Device{}, err
	}
	if err := validateDeviceURLWithOpts(avURL, allowLoopback); err != nil {
		return Device{}, err
	}
	parsedAV, err := url.Parse(avURL)
	if err != nil || !sameDeviceHost(parsedDesc, parsedAV) {
		return Device{}, fmt.Errorf("%w: AVTransport controlURL host does not match description host", ErrInvalidDeviceURL)
	}

	var rcURL string
	if rcCtrl != "" {
		resolved, rErr := resolveControlURL(baseURL, rcCtrl)
		if rErr != nil {
			return Device{}, rErr
		}
		if err := validateDeviceURLWithOpts(resolved, allowLoopback); err != nil {
			return Device{}, err
		}
		parsedRC, pErr := url.Parse(resolved)
		if pErr != nil || !sameDeviceHost(parsedDesc, parsedRC) {
			return Device{}, fmt.Errorf("%w: RenderingControl controlURL host does not match description host", ErrInvalidDeviceURL)
		}
		rcURL = resolved
	}

	id := normalizeUDN(targetDev.UDN, descURL)
	name := strings.TrimSpace(targetDev.FriendlyName)
	if name == "" {
		name = parsedDesc.Host
	}

	return Device{
		ID:                  id,
		Name:                name,
		Manufacturer:        strings.TrimSpace(targetDev.Manufacturer),
		Model:               strings.TrimSpace(targetDev.ModelName),
		Host:                parsedDesc.Host,
		DescriptionURL:      descURL,
		AVTransportURL:      avURL,
		RenderingControlURL: rcURL,
		Manual:              manual,
		LastSeen:            time.Now().UTC().Unix(),
	}, nil
}

func findRendererDevice(d *upnpDevice) (*upnpDevice, string, string) {
	if d == nil {
		return nil, "", ""
	}
	var avCtrl, rcCtrl string
	for _, svc := range d.Services {
		st := strings.TrimSpace(svc.ServiceType)
		cu := strings.TrimSpace(svc.ControlURL)
		if cu == "" {
			continue
		}
		if strings.HasPrefix(st, "urn:schemas-upnp-org:service:AVTransport:") && avCtrl == "" {
			avCtrl = cu
		}
		if strings.HasPrefix(st, "urn:schemas-upnp-org:service:RenderingControl:") && rcCtrl == "" {
			rcCtrl = cu
		}
	}
	if avCtrl != "" {
		return d, avCtrl, rcCtrl
	}
	for i := range d.Devices {
		if sub, subAV, subRC := findRendererDevice(&d.Devices[i]); sub != nil {
			return sub, subAV, subRC
		}
	}
	return nil, "", ""
}

func resolveControlURL(base *url.URL, controlURL string) (string, error) {
	ref, err := url.Parse(strings.TrimSpace(controlURL))
	if err != nil {
		return "", fmt.Errorf("cast: parse controlURL %q: %w", controlURL, err)
	}
	return base.ResolveReference(ref).String(), nil
}

func normalizeUDN(udn, fallbackURL string) string {
	s := strings.TrimSpace(udn)
	s = strings.TrimPrefix(s, "uuid:")
	s = strings.TrimPrefix(s, "UUID:")
	s = strings.TrimSpace(s)
	if s != "" {
		return s
	}
	sum := sha256.Sum256([]byte(fallbackURL))
	return hex.EncodeToString(sum[:12])
}
