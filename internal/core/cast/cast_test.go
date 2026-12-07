package cast

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

const sampleDeviceXML = `<?xml version="1.0" encoding="utf-8"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
    <friendlyName>Living Room TV</friendlyName>
    <manufacturer>AmbraLabs</manufacturer>
    <modelName>DLNA-Pro</modelName>
    <UDN>uuid:living-room-tv-001</UDN>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
        <controlURL>/upnp/control/avtransport</controlURL>
      </service>
      <service>
        <serviceType>urn:schemas-upnp-org:service:RenderingControl:1</serviceType>
        <controlURL>/upnp/control/rendering</controlURL>
      </service>
    </serviceList>
  </device>
</root>`

const nestedDeviceXML = `<?xml version="1.0" encoding="utf-8"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <deviceType>urn:schemas-upnp-org:device:Root:1</deviceType>
    <friendlyName>Parent Hub</friendlyName>
    <deviceList>
      <device>
        <deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
        <friendlyName>Bedroom Speaker</friendlyName>
        <UDN>uuid:bedroom-speaker</UDN>
        <serviceList>
          <service>
            <serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType>
            <controlURL>control/avt</controlURL>
          </service>
        </serviceList>
      </device>
    </deviceList>
  </device>
</root>`

func TestValidateDeviceURL(t *testing.T) {
	for _, bad := range []string{
		"",
		"ftp://127.0.0.1/desc.xml",
		"http://",
		"http://8.8.8.8/desc.xml",
		"https://1.1.1.1/desc.xml",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.0/desc.xml",
	} {
		if err := ValidateDeviceURL(bad); !errors.Is(err, ErrInvalidDeviceURL) {
			t.Fatalf("expected ErrInvalidDeviceURL for %q, got %v", bad, err)
		}
	}
	for _, good := range []string{
		"http://127.0.0.1:8080/desc.xml",
		"http://192.168.1.42:49152/description.xml",
		"https://10.0.0.5/device.xml",
	} {
		if err := ValidateDeviceURL(good); err != nil {
			t.Fatalf("expected valid LAN/loopback URL %q, got %v", good, err)
		}
	}
}

func TestAddManualDeviceAndSOAPActions(t *testing.T) {
	var (
		mu          sync.Mutex
		lastActions []string
		lastBodies  map[string]string = make(map[string]string)
		failAction  string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/desc.xml":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(sampleDeviceXML))
		case "/nested.xml":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(nestedDeviceXML))
		case "/no-avt.xml":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(`<root><device><friendlyName>NotRenderer</friendlyName></device></root>`))
		case "/bad.xml":
			_, _ = w.Write([]byte(`<not-xml`))
		case "/upnp/control/avtransport", "/upnp/control/rendering", "/control/avt":
			action := strings.Trim(r.Header.Get("SOAPAction"), `"`)
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastActions = append(lastActions, action)
			lastBodies[action] = string(raw)
			shouldFail := failAction != "" && strings.HasSuffix(action, "#"+failAction)
			mu.Unlock()
			if shouldFail {
				http.Error(w, "soap fault", http.StatusInternalServerError)
				return
			}
			switch {
			case strings.HasSuffix(action, "#GetTransportInfo"):
				_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><CurrentTransportState>PLAYING</CurrentTransportState></u:GetTransportInfoResponse></s:Body></s:Envelope>`))
			case strings.HasSuffix(action, "#GetPositionInfo"):
				_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetPositionInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"><TrackDuration>01:30:05</TrackDuration><RelTime>00:02:15</RelTime><TrackURI>http://127.0.0.1:8096/Videos/1/stream</TrackURI></u:GetPositionInfoResponse></s:Body></s:Envelope>`))
			default:
				_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><ok/></s:Body></s:Envelope>`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := NewManager()
	mgr.SetHTTPClient(srv.Client())
	ctx := context.Background()

	// Error cases on AddManualDevice
	if _, err := mgr.AddManualDevice(ctx, "http://8.8.8.8/desc.xml"); !errors.Is(err, ErrInvalidDeviceURL) {
		t.Fatalf("expected ErrInvalidDeviceURL, got %v", err)
	}
	if _, err := mgr.AddManualDevice(ctx, srv.URL+"/no-avt.xml"); !errors.Is(err, ErrUnsupportedMedia) {
		t.Fatalf("expected ErrUnsupportedMedia, got %v", err)
	}
	if _, err := mgr.AddManualDevice(ctx, srv.URL+"/bad.xml"); err == nil {
		t.Fatal("expected parse error for bad.xml")
	}
	if _, err := mgr.AddManualDevice(ctx, srv.URL+"/404"); err == nil {
		t.Fatal("expected HTTP error for 404")
	}

	// Add primary device
	dev, err := mgr.AddManualDevice(ctx, srv.URL+"/desc.xml")
	if err != nil {
		t.Fatalf("AddManualDevice failed: %v", err)
	}
	if dev.ID != "living-room-tv-001" || dev.Name != "Living Room TV" || !dev.Manual {
		t.Fatalf("unexpected device: %+v", dev)
	}
	if dev.AVTransportURL != srv.URL+"/upnp/control/avtransport" || dev.RenderingControlURL != srv.URL+"/upnp/control/rendering" {
		t.Fatalf("unexpected control URLs: %+v", dev)
	}

	// Add nested device (no RenderingControl)
	nested, err := mgr.AddManualDevice(ctx, srv.URL+"/nested.xml")
	if err != nil {
		t.Fatalf("AddManualDevice nested failed: %v", err)
	}
	if nested.ID != "bedroom-speaker" || nested.RenderingControlURL != "" {
		t.Fatalf("unexpected nested device: %+v", nested)
	}
	if len(mgr.Devices()) != 2 {
		t.Fatalf("expected 2 cached devices, got %d", len(mgr.Devices()))
	}

	// SOAP actions
	if err := mgr.SetAVTransportURI(ctx, dev.ID, "http://127.0.0.1:8096/Videos/1/stream?a=1&b=2", MediaMetadata{
		Title:     `Tom & Jerry <HD> "Special"`,
		Artist:    "Studio & Co",
		Album:     "Classics",
		MediaType: "Video",
	}); err != nil {
		t.Fatalf("SetAVTransportURI failed: %v", err)
	}
	mu.Lock()
	setBody := lastBodies[avTransportService+"#SetAVTransportURI"]
	mu.Unlock()
	if !strings.Contains(setBody, "&amp;amp;") || !strings.Contains(setBody, "object.item.videoItem") {
		t.Fatalf("expected double-escaped DIDL-Lite XML in SetAVTransportURI, got: %s", setBody)
	}

	// Audio DIDL-Lite check
	if err := mgr.SetAVTransportURI(ctx, dev.ID, "http://127.0.0.1:8096/Audio/1/stream", MediaMetadata{
		Title:     "Song",
		MediaType: "Audio",
	}); err != nil {
		t.Fatalf("SetAVTransportURI audio failed: %v", err)
	}

	if err := mgr.Play(ctx, dev.ID); err != nil {
		t.Fatalf("Play failed: %v", err)
	}
	if err := mgr.Pause(ctx, dev.ID); err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	if err := mgr.Stop(ctx, dev.ID); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := mgr.Seek(ctx, dev.ID, 3665); err != nil {
		t.Fatalf("Seek failed: %v", err)
	}
	mu.Lock()
	seekBody := lastBodies[avTransportService+"#Seek"]
	mu.Unlock()
	if !strings.Contains(seekBody, "<Target>01:01:05</Target>") {
		t.Fatalf("expected HH:MM:SS seek target 01:01:05, got %s", seekBody)
	}
	if err := mgr.Seek(ctx, dev.ID, -10); err != nil {
		t.Fatalf("Seek negative clamp failed: %v", err)
	}

	// Volume clamping & missing RenderingControl error
	if err := mgr.SetVolume(ctx, dev.ID, 150); err != nil {
		t.Fatalf("SetVolume failed: %v", err)
	}
	if err := mgr.SetVolume(ctx, dev.ID, -5); err != nil {
		t.Fatalf("SetVolume clamp 0 failed: %v", err)
	}
	if err := mgr.SetVolume(ctx, nested.ID, 50); !errors.Is(err, ErrNoVolumeControl) {
		t.Fatalf("expected ErrNoVolumeControl, got %v", err)
	}

	// GetStatus (GetTransportInfo + GetPositionInfo)
	status, err := mgr.GetStatus(ctx, dev.ID)
	if err != nil {
		t.Fatalf("GetStatus failed: %v", err)
	}
	if status.State != "PLAYING" || status.PositionSeconds != 135 || status.DurationSeconds != 5405 || status.CurrentURI == "" {
		t.Fatalf("unexpected playback status: %+v", status)
	}

	// SOAP failure handling
	mu.Lock()
	failAction = "Play"
	mu.Unlock()
	if err := mgr.Play(ctx, dev.ID); err == nil {
		t.Fatal("expected error when SOAP returns 500")
	}

	// Unknown device errors
	if err := mgr.Play(ctx, "missing"); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("expected ErrDeviceNotFound, got %v", err)
	}
	if _, err := mgr.GetStatus(ctx, "missing"); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("expected ErrDeviceNotFound, got %v", err)
	}

	// RemoveDevice
	if !mgr.RemoveDevice(nested.ID) || mgr.RemoveDevice(nested.ID) {
		t.Fatal("unexpected RemoveDevice behavior")
	}
}

func TestSSDPDiscoverMockUDP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(sampleDeviceXML))
	}))
	defer srv.Close()

	// Spin up a local UDP responder mimicking an SSDP MediaRenderer.
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Skipf("udp listen unavailable: %v", err)
	}
	defer pc.Close()

	go func() {
		buf := make([]byte, 2048)
		_ = pc.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, addr, rErr := pc.ReadFromUDP(buf)
		if rErr != nil || n == 0 {
			return
		}
		reply := "HTTP/1.1 200 OK\r\nST: urn:schemas-upnp-org:device:MediaRenderer:1\r\nLOCATION: " + srv.URL + "/desc.xml\r\n\r\n"
		_, _ = pc.WriteToUDP([]byte(reply), addr)
	}()

	mgr := NewManager()
	mgr.SetHTTPClient(srv.Client())
	mgr.SetSSDPAddr(pc.LocalAddr().String())

	devices, err := mgr.Discover(context.Background(), 300*time.Millisecond)
	if err != nil {
		t.Fatalf("Discover returned error: %v", err)
	}
	if len(devices) != 1 || devices[0].ID != "living-room-tv-001" {
		t.Fatalf("expected discovered device living-room-tv-001, got %+v", devices)
	}

	// Time helpers edge cases
	if parseDLNATime("NOT_IMPLEMENTED") != 0 || parseDLNATime("bad") != 0 || parseDLNATime("-1:00:00") != 0 {
		t.Fatal("unexpected parseDLNATime edge case behavior")
	}
}

func TestLANOnlyHTTPClientAndEdgeCases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir-ok":
			http.Redirect(w, r, "/desc-no-udn.xml", http.StatusFound)
		case "/redir-public":
			http.Redirect(w, r, "http://8.8.8.8/evil.xml", http.StatusFound)
		case "/redir-loop":
			http.Redirect(w, r, "/redir-loop", http.StatusFound)
		case "/desc-no-udn.xml":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(`<root><URLBase>` + "http://" + r.Host + `</URLBase><device><serviceList><service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><controlURL>/avt</controlURL></service></serviceList></device></root>`))
		case "/avt":
			action := strings.Trim(r.Header.Get("SOAPAction"), `"`)
			if strings.HasSuffix(action, "#GetPositionInfo") {
				http.Error(w, "fail pos", http.StatusInternalServerError)
				return
			}
			if strings.HasSuffix(action, "#GetTransportInfo") {
				_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><r/></s:Body></s:Envelope>`))
				return
			}
			_, _ = w.Write([]byte(`<ok/>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Use default LAN-only HTTP client (do NOT call SetHTTPClient)
	mgr := NewManager()
	mgr.SetHTTPClient(nil) // no-op
	ctx := context.Background()

	// Redirect to loopback succeeds, URLBase + empty friendlyName + fallback UDN hash exercised
	dev, err := mgr.AddManualDevice(ctx, srv.URL+"/redir-ok")
	if err != nil {
		t.Fatalf("AddManualDevice via loopback redirect failed: %v", err)
	}
	if dev.ID == "" || dev.Name == "" {
		t.Fatalf("expected fallback ID and Name, got %+v", dev)
	}

	// Redirect to public internet is blocked
	if _, err := mgr.AddManualDevice(ctx, srv.URL+"/redir-public"); err == nil {
		t.Fatal("expected redirect to public IP to be blocked")
	}

	// Too many redirects blocked
	if _, err := mgr.AddManualDevice(ctx, srv.URL+"/redir-loop"); err == nil {
		t.Fatal("expected redirect loop to be blocked")
	}

	// GetStatus when GetTransportInfo returns empty state -> UNKNOWN, and GetPositionInfo fails gracefully
	st, err := mgr.GetStatus(ctx, dev.ID)
	if err != nil || st.State != "UNKNOWN" {
		t.Fatalf("expected UNKNOWN status fallback, got st=%+v err=%v", st, err)
	}

	// Missing device errors across all SOAP actions
	for _, fn := range []func() error{
		func() error { return mgr.SetAVTransportURI(ctx, "nope", "http://127.0.0.1/a.mp4", MediaMetadata{}) },
		func() error { return mgr.Pause(ctx, "nope") },
		func() error { return mgr.Stop(ctx, "nope") },
		func() error { return mgr.Seek(ctx, "nope", 10) },
		func() error { return mgr.SetVolume(ctx, "nope", 50) },
		func() error { _, err := mgr.GetTransportInfo(ctx, "nope"); return err },
		func() error { _, err := mgr.GetPositionInfo(ctx, "nope"); return err },
	} {
		if err := fn(); !errors.Is(err, ErrDeviceNotFound) {
			t.Fatalf("expected ErrDeviceNotFound, got %v", err)
		}
	}

	// localhost DNS resolution via resolveLANOrLoopback
	if ips, err := resolveLANOrLoopback(ctx, "localhost"); err != nil || len(ips) == 0 {
		t.Fatalf("expected localhost resolution to succeed, got ips=%v err=%v", ips, err)
	}

	// Discover with default timeout and invalid SSDP addr returns cached devices gracefully
	mgr.SetSSDPAddr("invalid-addr-no-port")
	devs, err := mgr.Discover(ctx, 0)
	if err != nil || len(devs) != 1 {
		t.Fatalf("expected graceful discover with cached device, got devs=%+v err=%v", devs, err)
	}

	// Empty DIDL title fallback
	didl := buildDIDLLite("http://127.0.0.1/v.mp4", MediaMetadata{})
	if !strings.Contains(didl, "Ambra Media") {
		t.Fatalf("expected default title in DIDL-Lite: %s", didl)
	}
}

func TestCastAdditionalCoverage(t *testing.T) {
	if loc := parseSSDPLocation([]byte("HTTP/1.1 200 OK\r\nST: foo\r\nlocation: http://127.0.0.1/d.xml\r\n")); loc != "http://127.0.0.1/d.xml" {
		t.Fatalf("unexpected parseSSDPLocation: %q", loc)
	}
	if loc := parseSSDPLocation([]byte("NO-COLON-LINE\r\n")); loc != "" {
		t.Fatalf("expected empty location, got %q", loc)
	}
	if err := validateLANOrLoopbackAddr(netip.Addr{}); err == nil {
		t.Fatal("expected error for invalid netip.Addr")
	}
	if _, err := resolveControlURL(nil, "://bad"); err == nil {
		t.Fatal("expected error for invalid controlURL")
	}
	if got := extractXMLElement([]byte(`<bad`), "TrackURI"); got != "" {
		t.Fatalf("expected empty extractXMLElement on malformed xml, got %q", got)
	}
	mgr := NewManager()
	if _, err := mgr.sendSOAP(context.Background(), "http://8.8.8.8/avt", avTransportService, "Play", ""); !errors.Is(err, ErrInvalidDeviceURL) {
		t.Fatalf("expected ErrInvalidDeviceURL from sendSOAP, got %v", err)
	}
}
