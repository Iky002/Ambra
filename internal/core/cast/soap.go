package cast

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// SetAVTransportURI instructs the renderer to load mediaURL with properly XML-escaped DIDL-Lite metadata.
func (m *Manager) SetAVTransportURI(ctx context.Context, deviceID, mediaURL string, meta MediaMetadata) error {
	dev, ok := m.GetDevice(deviceID)
	if !ok {
		return ErrDeviceNotFound
	}
	didl := buildDIDLLite(mediaURL, meta)
	body := fmt.Sprintf(
		`<InstanceID>0</InstanceID><CurrentURI>%s</CurrentURI><CurrentURIMetaData>%s</CurrentURIMetaData>`,
		xmlEscape(mediaURL),
		xmlEscape(didl),
	)
	_, err := m.sendSOAP(ctx, dev.AVTransportURL, avTransportService, "SetAVTransportURI", body)
	return err
}

// Play starts or resumes playback on the renderer.
func (m *Manager) Play(ctx context.Context, deviceID string) error {
	dev, ok := m.GetDevice(deviceID)
	if !ok {
		return ErrDeviceNotFound
	}
	_, err := m.sendSOAP(ctx, dev.AVTransportURL, avTransportService, "Play", `<InstanceID>0</InstanceID><Speed>1</Speed>`)
	return err
}

// Pause pauses playback on the renderer.
func (m *Manager) Pause(ctx context.Context, deviceID string) error {
	dev, ok := m.GetDevice(deviceID)
	if !ok {
		return ErrDeviceNotFound
	}
	_, err := m.sendSOAP(ctx, dev.AVTransportURL, avTransportService, "Pause", `<InstanceID>0</InstanceID><Speed>1</Speed>`)
	return err
}

// Stop stops playback on the renderer.
func (m *Manager) Stop(ctx context.Context, deviceID string) error {
	dev, ok := m.GetDevice(deviceID)
	if !ok {
		return ErrDeviceNotFound
	}
	_, err := m.sendSOAP(ctx, dev.AVTransportURL, avTransportService, "Stop", `<InstanceID>0</InstanceID>`)
	return err
}

// Seek jumps playback to positionSeconds formatted as HH:MM:SS.
func (m *Manager) Seek(ctx context.Context, deviceID string, positionSeconds float64) error {
	dev, ok := m.GetDevice(deviceID)
	if !ok {
		return ErrDeviceNotFound
	}
	target := formatDLNATime(positionSeconds)
	body := fmt.Sprintf(
		`<InstanceID>0</InstanceID><Unit>REL_TIME</Unit><Target>%s</Target>`,
		xmlEscape(target),
	)
	_, err := m.sendSOAP(ctx, dev.AVTransportURL, avTransportService, "Seek", body)
	return err
}

// SetVolume sets the Master channel volume (clamped to 0..100) via RenderingControl.
func (m *Manager) SetVolume(ctx context.Context, deviceID string, volume int) error {
	dev, ok := m.GetDevice(deviceID)
	if !ok {
		return ErrDeviceNotFound
	}
	if strings.TrimSpace(dev.RenderingControlURL) == "" {
		return ErrNoVolumeControl
	}
	if volume < 0 {
		volume = 0
	}
	if volume > 100 {
		volume = 100
	}
	body := fmt.Sprintf(
		`<InstanceID>0</InstanceID><Channel>Master</Channel><DesiredVolume>%d</DesiredVolume>`,
		volume,
	)
	_, err := m.sendSOAP(ctx, dev.RenderingControlURL, renderingControlSvc, "SetVolume", body)
	return err
}

// GetTransportInfo queries the current transport state (PLAYING, PAUSED_PLAYBACK, STOPPED, etc.).
func (m *Manager) GetTransportInfo(ctx context.Context, deviceID string) (string, error) {
	dev, ok := m.GetDevice(deviceID)
	if !ok {
		return "", ErrDeviceNotFound
	}
	raw, err := m.sendSOAP(ctx, dev.AVTransportURL, avTransportService, "GetTransportInfo", `<InstanceID>0</InstanceID>`)
	if err != nil {
		return "", err
	}
	state := extractXMLElement(raw, "CurrentTransportState")
	if state == "" {
		state = "UNKNOWN"
	}
	return state, nil
}

// GetPositionInfo queries current position, track duration, and current URI.
func (m *Manager) GetPositionInfo(ctx context.Context, deviceID string) (PlaybackStatus, error) {
	dev, ok := m.GetDevice(deviceID)
	if !ok {
		return PlaybackStatus{}, ErrDeviceNotFound
	}
	raw, err := m.sendSOAP(ctx, dev.AVTransportURL, avTransportService, "GetPositionInfo", `<InstanceID>0</InstanceID>`)
	if err != nil {
		return PlaybackStatus{}, err
	}
	return PlaybackStatus{
		DeviceID:        dev.ID,
		State:           "UNKNOWN",
		PositionSeconds: parseDLNATime(extractXMLElement(raw, "RelTime")),
		DurationSeconds: parseDLNATime(extractXMLElement(raw, "TrackDuration")),
		CurrentURI:      extractXMLElement(raw, "TrackURI"),
	}, nil
}

// GetStatus combines GetTransportInfo and GetPositionInfo into a single PlaybackStatus.
func (m *Manager) GetStatus(ctx context.Context, deviceID string) (PlaybackStatus, error) {
	state, err := m.GetTransportInfo(ctx, deviceID)
	if err != nil {
		return PlaybackStatus{}, err
	}
	pos, err := m.GetPositionInfo(ctx, deviceID)
	if err != nil {
		return PlaybackStatus{
			DeviceID: deviceID,
			State:    state,
		}, nil
	}
	pos.State = state
	return pos, nil
}

func (m *Manager) sendSOAP(ctx context.Context, controlURL, serviceType, action, innerXML string) ([]byte, error) {
	if err := m.validateDeviceURL(controlURL); err != nil {
		return nil, err
	}
	envelope := fmt.Sprintf(
		`<?xml version="1.0" encoding="utf-8"?>`+
			`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">`+
			`<s:Body><u:%s xmlns:u="%s">%s</u:%s></s:Body></s:Envelope>`,
		action, serviceType, innerXML, action,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, controlURL, strings.NewReader(envelope))
	if err != nil {
		return nil, fmt.Errorf("cast: build SOAP %s request: %w", action, err)
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", fmt.Sprintf(`"%s#%s"`, serviceType, action))

	resp, err := m.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("cast: SOAP %s failed: %w", action, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSOAPResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("cast: read SOAP %s response: %w", action, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cast: SOAP %s returned HTTP %d", action, resp.StatusCode)
	}
	return body, nil
}

func buildDIDLLite(mediaURL string, meta MediaMetadata) string {
	title := strings.TrimSpace(meta.Title)
	if title == "" {
		title = "Ambra Media"
	}
	upnpClass := "object.item.videoItem"
	mimeType := strings.TrimSpace(meta.ContentType)
	if strings.EqualFold(meta.MediaType, "Audio") {
		upnpClass = "object.item.audioItem.musicTrack"
		if mimeType == "" {
			mimeType = "audio/mpeg"
		}
	} else if mimeType == "" {
		mimeType = "video/mp4"
	}

	var b strings.Builder
	b.WriteString(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">`)
	b.WriteString(`<item id="0" parentID="-1" restricted="1">`)
	b.WriteString(`<dc:title>`)
	b.WriteString(xmlEscape(title))
	b.WriteString(`</dc:title>`)
	if strings.TrimSpace(meta.Artist) != "" {
		b.WriteString(`<upnp:artist>`)
		b.WriteString(xmlEscape(strings.TrimSpace(meta.Artist)))
		b.WriteString(`</upnp:artist>`)
	}
	if strings.TrimSpace(meta.Album) != "" {
		b.WriteString(`<upnp:album>`)
		b.WriteString(xmlEscape(strings.TrimSpace(meta.Album)))
		b.WriteString(`</upnp:album>`)
	}
	b.WriteString(`<upnp:class>`)
	b.WriteString(upnpClass)
	b.WriteString(`</upnp:class>`)
	b.WriteString(fmt.Sprintf(`<res protocolInfo="http-get:*:%s:*">`, xmlEscape(mimeType)))
	b.WriteString(xmlEscape(mediaURL))
	b.WriteString(`</res></item></DIDL-Lite>`)
	return b.String()
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func formatDLNATime(seconds float64) string {
	if seconds < 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		seconds = 0
	}
	total := int64(math.Floor(seconds))
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

func parseDLNATime(raw string) float64 {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "NOT_IMPLEMENTED") {
		return 0
	}
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return 0
	}
	h, err1 := strconv.ParseFloat(parts[0], 64)
	m, err2 := strconv.ParseFloat(parts[1], 64)
	sec, err3 := strconv.ParseFloat(parts[2], 64)
	if err1 != nil || err2 != nil || err3 != nil || h < 0 || m < 0 || sec < 0 {
		return 0
	}
	return h*3600 + m*60 + sec
}

func extractXMLElement(raw []byte, localName string) string {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local == localName {
			var val string
			if err := dec.DecodeElement(&val, &se); err == nil {
				return strings.TrimSpace(val)
			}
			return ""
		}
	}
}
