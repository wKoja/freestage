// Package mtx is a client for the MediaMTX control API (v3).
//
// MediaMTX does all media work: ingest (RTMP/SRT/WHIP), LL-HLS and WebRTC
// output, and recording. It never transcodes video. This process tells it
// which paths to record, reads which paths are live, and kicks publishers.
package mtx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// InternalUser is the username this process presents to MediaMTX. The auth
// hook grants it everything.
const InternalUser = "freestage"

// ViewerUser is presented, with the same secret, by the proxies that forward
// viewer requests (WebRTC playback, replays). The auth hook lets it read and
// nothing else, so a request a viewer manages to shape can never publish.
const ViewerUser = "freestage-viewer"

type Client struct {
	api    string
	secret string
	http   *http.Client
}

func New(apiURL, secret string) *Client {
	return &Client{
		api:    strings.TrimRight(apiURL, "/"),
		secret: secret,
		http:   &http.Client{Timeout: 5 * time.Second},
	}
}

// Path is one entry of /v3/paths/list. Deprecated field names are decoded
// alongside their replacements so the client works across MediaMTX versions.
type Path struct {
	Name          string      `json:"name"`
	ConfName      string      `json:"confName"`
	Source        *PathSource `json:"source"`
	Available     *bool       `json:"available"`
	Ready         *bool       `json:"ready"`
	Tracks        []string    `json:"tracks"`
	Tracks2       []Track     `json:"tracks2"`
	InboundBytes  *int64      `json:"inboundBytes"`
	BytesReceived *int64      `json:"bytesReceived"`
}

type PathSource struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type Track struct {
	Codec string `json:"codec"`
}

// IsAvailable reports whether the path has a publisher whose stream is ready.
func (p *Path) IsAvailable() bool {
	if p.Available != nil {
		return *p.Available
	}
	return p.Ready != nil && *p.Ready
}

// Codecs lists the codecs of the published tracks.
func (p *Path) Codecs() []string {
	if len(p.Tracks2) > 0 {
		out := make([]string, len(p.Tracks2))
		for i, t := range p.Tracks2 {
			out[i] = t.Codec
		}
		return out
	}
	return p.Tracks
}

// HasVideo reports whether any published track is video.
func (p *Path) HasVideo() bool {
	for _, c := range p.Codecs() {
		if IsVideoCodec(c) {
			return true
		}
	}
	return false
}

// BytesIn is the total received from the publisher.
func (p *Path) BytesIn() int64 {
	if p.InboundBytes != nil {
		return *p.InboundBytes
	}
	if p.BytesReceived != nil {
		return *p.BytesReceived
	}
	return 0
}

// IsVideoCodec classifies MediaMTX codec names.
func IsVideoCodec(c string) bool {
	switch c {
	case "AV1", "VP8", "VP9", "H264", "H265", "MPEG-4 Video", "MPEG-1/2 Video", "M-JPEG":
		return true
	}
	return false
}

type list[T any] struct {
	PageCount int `json:"pageCount"`
	Items     []T `json:"items"`
}

// Paths returns every path MediaMTX currently knows about.
func (c *Client) Paths(ctx context.Context) ([]Path, error) {
	var l list[Path]
	if err := c.get(ctx, "/v3/paths/list?itemsPerPage=10000", &l); err != nil {
		return nil, err
	}
	return l.Items, nil
}

// WebRTCSession is one entry of /v3/webrtc/sessions/list.
type WebRTCSession struct {
	ID            string `json:"id"`
	Path          string `json:"path"`
	State         string `json:"state"`
	OutboundBytes *int64 `json:"outboundBytes"`
	BytesSent     *int64 `json:"bytesSent"`
}

func (s *WebRTCSession) Sent() int64 {
	if s.OutboundBytes != nil {
		return *s.OutboundBytes
	}
	if s.BytesSent != nil {
		return *s.BytesSent
	}
	return 0
}

// WebRTCSessions lists WebRTC sessions (readers and WHIP publishers).
func (c *Client) WebRTCSessions(ctx context.Context) ([]WebRTCSession, error) {
	var l list[WebRTCSession]
	if err := c.get(ctx, "/v3/webrtc/sessions/list?itemsPerPage=10000", &l); err != nil {
		return nil, err
	}
	return l.Items, nil
}

// kickEndpoints maps a path source type to the endpoint that disconnects it.
var kickEndpoints = map[string]string{
	"rtmpConn":      "/v3/rtmp/conns/kick/",
	"rtmpsConn":     "/v3/rtmps/conns/kick/",
	"srtConn":       "/v3/srt/conns/kick/",
	"webRTCSession": "/v3/webrtc/sessions/kick/",
	"rtspSession":   "/v3/rtsp/sessions/kick/",
	"rtspsSession":  "/v3/rtsps/sessions/kick/",
}

// Kick disconnects a path's publisher.
func (c *Client) Kick(ctx context.Context, src PathSource) error {
	ep, ok := kickEndpoints[src.Type]
	if !ok {
		return fmt.Errorf("cannot kick source of type %q", src.Type)
	}
	return c.do(ctx, http.MethodPost, ep+url.PathEscape(src.ID), nil, nil)
}

// PathConf is the subset of per-path configuration this process manages.
// Pointer fields are omitted when nil so a patch touches only what is set.
type PathConf struct {
	Name                  string  `json:"name,omitempty"`
	Record                *bool   `json:"record,omitempty"`
	RecordDeleteAfter     *string `json:"recordDeleteAfter,omitempty"`
	RunOnAvailable        *string `json:"runOnAvailable,omitempty"`
	RunOnAvailableRestart *bool   `json:"runOnAvailableRestart,omitempty"`
	RunOnDemand           *string `json:"runOnDemand,omitempty"`
}

// PathConfs lists configured paths keyed by name.
func (c *Client) PathConfs(ctx context.Context) (map[string]PathConf, error) {
	var l list[PathConf]
	if err := c.get(ctx, "/v3/config/paths/list?itemsPerPage=10000", &l); err != nil {
		return nil, err
	}
	out := make(map[string]PathConf, len(l.Items))
	for _, p := range l.Items {
		out[p.Name] = p
	}
	return out, nil
}

func (c *Client) AddPathConf(ctx context.Context, name string, conf PathConf) error {
	conf.Name = ""
	return c.do(ctx, http.MethodPost, "/v3/config/paths/add/"+name, conf, nil)
}

func (c *Client) PatchPathConf(ctx context.Context, name string, conf PathConf) error {
	conf.Name = ""
	return c.do(ctx, http.MethodPatch, "/v3/config/paths/patch/"+name, conf, nil)
}

func (c *Client) DeletePathConf(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/v3/config/paths/delete/"+name, nil, nil)
}

// Recording lists the recorded segments of one path.
type Recording struct {
	Name     string             `json:"name"`
	Segments []RecordingSegment `json:"segments"`
}

type RecordingSegment struct {
	Start time.Time `json:"start"`
}

func (c *Client) Recording(ctx context.Context, path string) (*Recording, error) {
	var r Recording
	if err := c.get(ctx, "/v3/recordings/get/"+path, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// DeleteSegment removes one recorded segment.
func (c *Client) DeleteSegment(ctx context.Context, path string, start time.Time) error {
	q := url.Values{"path": {path}, "start": {start.Format(time.RFC3339Nano)}}
	return c.do(ctx, http.MethodDelete, "/v3/recordings/segments/delete?"+q.Encode(), nil, nil)
}

// StatusError is a non-2xx API response.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string { return fmt.Sprintf("mediamtx: HTTP %d: %s", e.Code, e.Body) }

// IsNotFound reports whether err is a 404 from the API.
func IsNotFound(err error) bool {
	se, ok := err.(*StatusError)
	return ok && se.Code == http.StatusNotFound
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(InternalUser, c.secret)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &StatusError{Code: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	if out == nil {
		io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
