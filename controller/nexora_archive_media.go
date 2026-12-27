package controller

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
)

var errArchiveMedia = errors.New("archive media unavailable or incomplete")

// Archive all videos in the provider's order. In particular, the public
// /videos/.../content endpoint alone only returns the first video.
func archiveTaskVideos(ctx context.Context, task *model.Task, maxBytes int64, consume func(types.TaskArtifact, io.Reader) error) error {
	if task == nil || task.Status != model.TaskStatusSuccess || !task.ResultRetrievable() || maxBytes <= 0 {
		return errArchiveMedia
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The archive admits non-plugin jobs only for video routes, actions
	// or explicit video models. Keep public legacy download rules unchanged.
	if !taskHasPluginExecution(task) && task.Platform != constant.TaskPlatformSuno && strings.TrimSpace(task.GetResultURL()) != "" {
		descriptor := &relaychannel.TaskContentRequest{URL: task.GetResultURL(), Method: http.MethodGet, Credentialless: true}
		return archiveVideo(ctx, task, types.TaskArtifact{Key: "video", Type: "video"}, descriptor, maxBytes, consume)
	}
	artifacts, err := projectTaskArtifacts(task)
	if err != nil || len(artifacts) == 0 {
		return errArchiveMedia
	}
	adaptor, err := initTaskArtifactAdaptor(task)
	if err != nil {
		return errArchiveMedia
	}
	provider, ok := adaptor.(relaychannel.TaskContentRequestProvider)
	if !ok {
		return errArchiveMedia
	}
	return archiveVideoArtifacts(ctx, task, artifacts, provider, maxBytes, consume)
}

func isArchiveVideo(artifact types.TaskArtifact) bool {
	if artifact.Type != "file" {
		return artifact.Type == "video"
	}
	mt, err := archiveMediaType(artifact.MimeType)
	return err == nil && strings.HasPrefix(mt, "video/")
}

func archiveVideoArtifacts(ctx context.Context, task *model.Task, artifacts []types.TaskArtifact, provider relaychannel.TaskContentRequestProvider, maxBytes int64, consume func(types.TaskArtifact, io.Reader) error) error {
	found := false
	for _, artifact := range artifacts {
		if !isArchiveVideo(artifact) {
			continue
		}
		if artifact.Type == "file" {
			artifact.Type = "video"
			artifact.MimeType, _ = archiveMediaType(artifact.MimeType)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		descriptor, err := provider.BuildContentRequest(ctx, task, artifact.Key, relaychannel.TaskArtifactClientRequest{Method: http.MethodGet})
		if err != nil || descriptor == nil {
			return errArchiveMedia
		}
		if err := archiveVideo(ctx, task, artifact, descriptor, maxBytes, consume); err != nil {
			return err
		}
		found = true
	}
	if !found {
		return errArchiveMedia
	}
	return nil
}

func archiveVideo(ctx context.Context, task *model.Task, artifact types.TaskArtifact, descriptor *relaychannel.TaskContentRequest, maxBytes int64, consume func(types.TaskArtifact, io.Reader) error) error {
	save := func(contentType string, size int64, body io.Reader) error {
		mediaType, err := archiveMediaType(contentType)
		if err != nil || (mediaType != "" && !strings.HasPrefix(mediaType, "video/")) {
			return errArchiveMedia
		}
		if mediaType != "" {
			artifact.MimeType = mediaType
		}
		return consumeArchiveStream(ctx, body, size, maxBytes, func(r io.Reader) error {
			return consume(artifact, r)
		})
	}
	decode := func(contentType, payload string) error {
		body, size, err := taskMediaDecoder(payload)
		if err != nil {
			return errArchiveMedia
		}
		return save(contentType, size, body)
	}
	if raw := strings.TrimSpace(descriptor.URL); strings.HasPrefix(raw, "data:") {
		return readTaskMediaDataURL(raw, decode)
	}
	err := fetchTaskMediaHTTP(ctx, nil, task, descriptor, func(resp *http.Response) error {
		if !archiveFullResponse(resp) {
			return errArchiveMedia
		}
		if len(descriptor.ContentPath) > 0 {
			return readTaskMediaContentPath(resp.Body, descriptor, decode)
		}
		return save(resp.Header.Get("Content-Type"), resp.ContentLength, resp.Body)
	})
	// Provider errors may contain signed URLs or authorization material.
	var proxyErr *taskMediaProxyError
	if errors.As(err, &proxyErr) {
		return errArchiveMedia
	}
	return err
}

type archiveReferencePolicy struct {
	network     *common.SSRFProtection
	publicHTTPS bool
}

func newArchiveReferencePolicy(settings system_setting.FetchSetting) (archiveReferencePolicy, error) {
	// Disabled gateway filters can contain stale deny-all allowlists. The
	// archive still requires public IPv4 HTTPS, as the bridge does.
	if !settings.EnableSSRFProtection {
		return archiveReferencePolicy{
			network:     &common.SSRFProtection{AllowedPorts: []int{443}},
			publicHTTPS: true,
		}, nil
	}
	network, err := common.NewSSRFProtectionFromFetchSetting(false, settings.DomainFilterMode, settings.IpFilterMode,
		settings.DomainList, settings.IpList, settings.AllowedPorts, false)
	return archiveReferencePolicy{network: network}, err
}

func (p archiveReferencePolicy) allowsURL(u *url.URL) bool {
	if u == nil || u.User != nil || u.Fragment != "" || u.Hostname() == "" || strings.Contains(u.Hostname(), "%") {
		return false
	}
	if p.publicHTTPS {
		host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		if u.Scheme != "https" || strings.Contains(host, ":") || !strings.Contains(host, ".") ||
			strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
			return false
		}
	}
	return p.network.ValidateURL(u.String()) == nil
}

func (p archiveReferencePolicy) allowsAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || (p.publicHTTPS && (port != "443" || strings.Contains(host, ":"))) {
		return false
	}
	return p.network.IsIPAccessAllowed(net.ParseIP(host))
}

// A submitted URL never receives a provider credential or a channel's
// private-network exception. Validate the address the kernel will connect
// to, even if DNS changes between redirects or global private IPs are allowed.
func archiveReference(ctx context.Context, rawURL string, maxBytes int64, consume func(string, io.Reader) error) error {
	if maxBytes <= 0 || len(rawURL) > 64<<10 {
		return errTaskMediaRequestRejected
	}
	policy, err := newArchiveReferencePolicy(*system_setting.GetFetchSetting())
	if err != nil {
		return errTaskMediaRequestRejected
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil || !policy.allowsURL(req.URL) {
		return errTaskMediaRequestRejected
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second, ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
		if !policy.allowsAddress(address) {
			return errTaskMediaRequestRejected
		}
		return nil
	}}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				if policy.publicHTTPS {
					network = "tcp4"
				}
				return dialer.DialContext(ctx, network, address)
			},
			DisableKeepAlives: true, DisableCompression: true,
			TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: taskMediaResponseHeaderTimeout,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || !policy.allowsURL(req.URL) {
				return errTaskMediaRequestRejected
			}
			req.Header = make(http.Header)
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errTaskMediaRequestRejected) {
			return errTaskMediaRequestRejected
		}
		return errArchiveMedia
	}
	defer resp.Body.Close()
	if !archiveFullResponse(resp) {
		return errArchiveMedia
	}
	mediaType, err := archiveMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return err
	}
	return consumeArchiveStream(ctx, resp.Body, resp.ContentLength, maxBytes, func(r io.Reader) error {
		return consume(mediaType, r)
	})
}

func archiveFullResponse(resp *http.Response) bool {
	encoding := resp.Header.Get("Content-Encoding")
	return resp.StatusCode == http.StatusOK && resp.Header.Get("Content-Range") == "" &&
		(encoding == "" || strings.EqualFold(encoding, "identity"))
}

func archiveMediaType(contentType string) (string, error) {
	if contentType == "" {
		return "", nil
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "", errArchiveMedia
	}
	if mediaType == "application/octet-stream" || mediaType == "binary/octet-stream" {
		return "", nil
	}
	if strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/") || strings.HasPrefix(mediaType, "image/") {
		return mediaType, nil
	}
	return "", errArchiveMedia
}

// Report a short or empty stream to the consumer before it commits a file.
// MaxBytesReader also rejects an overlong chunked response instead of
// silently treating the byte limit as EOF.
type archiveStream struct {
	ctx      context.Context
	body     io.Reader
	expected int64
	read     int64
	end      error
}

func (s *archiveStream) Read(p []byte) (int, error) {
	if s.end != nil {
		return 0, s.end
	}
	if err := s.ctx.Err(); err != nil {
		s.end = err
		return 0, err
	}
	n, err := s.body.Read(p)
	s.read += int64(n)
	if err == io.EOF && (s.read == 0 || s.expected >= 0 && s.read != s.expected) {
		err = io.ErrUnexpectedEOF
	}
	s.end = err
	return n, err
}

func consumeArchiveStream(ctx context.Context, body io.Reader, size, maxBytes int64, consume func(io.Reader) error) error {
	if size == 0 || size > maxBytes {
		return errArchiveMedia
	}
	stream := &archiveStream{ctx: ctx, body: http.MaxBytesReader(nil, io.NopCloser(body), maxBytes), expected: size}
	if err := consume(stream); err != nil {
		return err
	}
	if stream.end != io.EOF {
		return errArchiveMedia
	}
	return nil
}
