package soapcalls

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/textproto"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"

	"go2tv.app/go2tv/v3/internal/logging"
	"go2tv.app/go2tv/v3/internal/mediasource"
	"go2tv.app/go2tv/v3/metadata"
	"go2tv.app/go2tv/v3/utils"
)

type States struct {
	NewState    string
	ProcessStop bool
}

var (
	ErrNoMatchingFileType = errors.New("no matching file type")
	ErrZombieCallbacks    = errors.New("zombie callbacks, we should ignore those")
	// ErrSOAPStatus marks a renderer answering a SOAP action with a non-2xx status.
	ErrSOAPStatus = errors.New("SOAP HTTP status")
)

// TVPayload is the heart of Go2TV. We pass that type to the
// webserver. We need to explicitly initialize it.
type TVPayload struct {
	Logger                      *slog.Logger
	LogOutput                   io.Writer
	ctx                         context.Context
	CurrentTimers               map[string]*time.Timer
	InitialMediaRenderersStates map[string]bool
	MediaRenderersStates        map[string]*States
	FFmpegSeek                  int
	MediaDuration               float64
	FFmpegPath                  string
	FFmpegSubsPath              string
	FFmpegEmbeddedSubtitle      *utils.EmbeddedSubtitle
	TorrentSource               mediasource.Source
	// FFmpegAudioTrack mirrors utils.TranscodeOptions.AudioTrack.
	FFmpegAudioTrack     int
	EventURL             string
	ControlURL           string
	MediaURL             string
	MediaType            string
	MediaPath            string
	SubtitlesURL         string
	CallbackURL          string
	ConnectionManagerURL string
	RenderingControlURL  string
	PinnedIP             string
	listenAddress        string
	Metadata             metadata.Media
	mu                   sync.RWMutex
	initLogOnce          sync.Once
	Transcode            bool
	Seekable             bool
	// HideEmbeddedSubtitles (explicit "None") makes a direct-play server
	// advertise a never-shown SRT so the TV hides the file's embedded tracks.
	HideEmbeddedSubtitles bool
}

type getMuteRespBody struct {
	XMLName       xml.Name `xml:"Envelope"`
	Text          string   `xml:",chardata"`
	EncodingStyle string   `xml:"encodingStyle,attr"`
	S             string   `xml:"s,attr"`
	Body          struct {
		Text            string `xml:",chardata"`
		GetMuteResponse struct {
			Text        string `xml:",chardata"`
			U           string `xml:"u,attr"`
			CurrentMute string `xml:"CurrentMute"`
		} `xml:"GetMuteResponse"`
	} `xml:"Body"`
}

type getVolumeRespBody struct {
	XMLName       xml.Name `xml:"Envelope"`
	Text          string   `xml:",chardata"`
	EncodingStyle string   `xml:"encodingStyle,attr"`
	S             string   `xml:"s,attr"`
	Body          struct {
		Text              string `xml:",chardata"`
		GetVolumeResponse struct {
			Text          string `xml:",chardata"`
			U             string `xml:"u,attr"`
			CurrentVolume string `xml:"CurrentVolume"`
		} `xml:"GetVolumeResponse"`
	} `xml:"Body"`
}

type protocolInfoResponse struct {
	XMLName       xml.Name `xml:"Envelope"`
	Text          string   `xml:",chardata"`
	S             string   `xml:"s,attr"`
	EncodingStyle string   `xml:"encodingStyle,attr"`
	Body          struct {
		Text                    string `xml:",chardata"`
		GetProtocolInfoResponse struct {
			Text   string `xml:",chardata"`
			U      string `xml:"u,attr"`
			Source string `xml:"Source"`
			Sink   string `xml:"Sink"`
		} `xml:"GetProtocolInfoResponse"`
	} `xml:"Body"`
}

type getMediaInfoResponse struct {
	XMLName       xml.Name `xml:"Envelope"`
	Text          string   `xml:",chardata"`
	EncodingStyle string   `xml:"encodingStyle,attr"`
	S             string   `xml:"s,attr"`
	Body          struct {
		Text                 string `xml:",chardata"`
		GetMediaInfoResponse struct {
			XMLName            xml.Name `xml:"GetMediaInfoResponse"`
			Text               string   `xml:",chardata"`
			U                  string   `xml:"u,attr"`
			NrTracks           string   `xml:"NrTracks"`
			MediaDuration      string   `xml:"MediaDuration"`
			CurrentURI         string   `xml:"CurrentURI"`
			CurrentURIMetaData string   `xml:"CurrentURIMetaData"`
			NextURI            string   `xml:"NextURI"`
			NextURIMetaData    string   `xml:"NextURIMetaData"`
			PlayMedium         string   `xml:"PlayMedium"`
			RecordMedium       string   `xml:"RecordMedium"`
			WriteStatus        string   `xml:"WriteStatus"`
		} `xml:"GetMediaInfoResponse"`
	} `xml:"Body"`
}

type getTransportInfoResponse struct {
	XMLName       xml.Name `xml:"Envelope"`
	Text          string   `xml:",chardata"`
	S             string   `xml:"s,attr"`
	EncodingStyle string   `xml:"encodingStyle,attr"`
	Body          struct {
		Text                     string `xml:",chardata"`
		GetTransportInfoResponse struct {
			XMLName                xml.Name `xml:"GetTransportInfoResponse"`
			Text                   string   `xml:",chardata"`
			U                      string   `xml:"u,attr"`
			CurrentTransportState  string   `xml:"CurrentTransportState"`
			CurrentTransportStatus string   `xml:"CurrentTransportStatus"`
			CurrentSpeed           string   `xml:"CurrentSpeed"`
		} `xml:"GetTransportInfoResponse"`
	} `xml:"Body"`
}

type getPositionInfoResponse struct {
	XMLName       xml.Name `xml:"Envelope"`
	Text          string   `xml:",chardata"`
	S             string   `xml:"s,attr"`
	EncodingStyle string   `xml:"encodingStyle,attr"`
	Body          struct {
		Text                    string `xml:",chardata"`
		GetPositionInfoResponse struct {
			XMLName       xml.Name `xml:"GetPositionInfoResponse"`
			Text          string   `xml:",chardata"`
			U             string   `xml:"u,attr"`
			Track         string   `xml:"Track"`
			TrackDuration string   `xml:"TrackDuration"`
			TrackMetaData string   `xml:"TrackMetaData"`
			TrackURI      string   `xml:"TrackURI"`
			RelTime       string   `xml:"RelTime"`
			AbsTime       string   `xml:"AbsTime"`
			RelCount      string   `xml:"RelCount"`
			AbsCount      string   `xml:"AbsCount"`
		} `xml:"GetPositionInfoResponse"`
	} `xml:"Body"`
}

func (p *TVPayload) doSOAPRequestWithMPostFallback(client *http.Client, req *http.Request, payload []byte, method string) (*http.Response, error) {
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusMethodNotAllowed || req.Method != http.MethodPost {
		return res, nil
	}

	soapAction := headerGetCaseInsensitive(req.Header, "SOAPAction")
	if soapAction == "" {
		return res, nil
	}

	p.Log().Debug("POST returned 405, retrying with M-POST", "Method", method, "Action", "M-POST Fallback")

	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()

	mpostReq, err := http.NewRequestWithContext(req.Context(), "M-POST", req.URL.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}

	mpostReq.Header = req.Header.Clone()
	mpostReq.Host = req.Host

	// Hop-by-hop headers should not be forwarded
	mpostReq.Header.Del("Connection")
	mpostReq.Header.Del("Proxy-Connection")
	mpostReq.Header.Del("Keep-Alive")
	mpostReq.Header.Del("TE")
	mpostReq.Header.Del("Trailer")
	mpostReq.Header.Del("Upgrade")

	// M-POST uses MAN + namespaced SOAPACTION header
	headerDelCaseInsensitive(mpostReq.Header, "SOAPAction")
	mpostReq.Header.Set("MAN", `"http://schemas.xmlsoap.org/soap/envelope/"; ns=01`)
	mpostReq.Header.Set("01-SOAPACTION", soapAction)

	res, err = client.Do(mpostReq)
	if err != nil {
		return nil, err
	}

	return res, nil
}

func headerGetCaseInsensitive(h http.Header, key string) string {
	if v := h.Get(key); v != "" {
		return v
	}

	for k, values := range h {
		if strings.EqualFold(k, key) && len(values) > 0 {
			return values[0]
		}
	}

	return ""
}

func headerDelCaseInsensitive(h http.Header, key string) {
	h.Del(key)
	canonicalKey := textproto.CanonicalMIMEHeaderKey(key)
	for k := range h {
		if strings.EqualFold(k, key) && k != canonicalKey {
			delete(h, k)
		}
	}
}

func shouldRetrySetAVTransportLegacyMetadata(statusCode int, body []byte) bool {
	if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices {
		return false
	}

	bodyLower := strings.ToLower(string(body))
	return statusCode >= http.StatusInternalServerError ||
		strings.Contains(bodyLower, "upnperror") ||
		strings.Contains(bodyLower, "faultcode") ||
		strings.Contains(bodyLower, "errorcode")
}

func shouldRetrySetAVTransportAfterStop(statusCode int, body []byte) bool {
	if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices {
		return false
	}

	bodyLower := strings.ToLower(string(body))
	return strings.Contains(bodyLower, "<errorcode>701</errorcode>") ||
		strings.Contains(bodyLower, "transition not available")
}

func isHTTPSuccess(statusCode int) bool {
	return statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices
}

// validateSOAPResponse rejects SOAP faults even when a renderer returns HTTP 200.
func validateSOAPResponse(status int, body []byte) error {
	if !isHTTPSuccess(status) {
		return fmt.Errorf("%w %d: %s", ErrSOAPStatus, status, strings.TrimSpace(string(body)))
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	var envelope struct {
		Body struct {
			Fault *struct {
				Code    string `xml:"faultcode"`
				Message string `xml:"faultstring"`
				Detail  struct {
					Error struct {
						Code        string `xml:"errorCode"`
						Description string `xml:"errorDescription"`
					} `xml:"UPnPError"`
				} `xml:"detail"`
			} `xml:"Fault"`
		} `xml:"Body"`
	}
	if err := xml.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("SOAP response: %w", err)
	}
	if fault := envelope.Body.Fault; fault != nil {
		return fmt.Errorf("SOAP fault %s %s: %s %s", fault.Code, fault.Message, fault.Detail.Error.Code, fault.Detail.Error.Description)
	}
	return nil
}

func (p *TVPayload) setAVTransportSoapCall() error {
	return p.setAVTransportSoapCallContext(p.Context())
}

func (p *TVPayload) setAVTransportSoapCallContext(ctx context.Context) error {
	if ctx == nil {
		ctx = p.Context()
	}

	parsedURLtransport, err := url.Parse(p.ControlURL)
	if err != nil {
		p.Log().Error("", "Method", "setAVTransportSoapCall", "Action", "URL Parse", "error", err)
		return fmt.Errorf("setAVTransportSoapCall parse error: %w", err)
	}

	xmlData, err := setAVTransportSoapBuildWithCompatContext(ctx, p, false)
	if err != nil {
		p.Log().Error("", "Method", "setAVTransportSoapCall", "Action", "setAVTransportSoapBuild", "error", err)
		return fmt.Errorf("setAVTransportSoapCall soap build error: %w", err)
	}

	client := p.httpClient(parsedURLtransport)

	send := func(payload []byte, action string) (int, []byte, error) {
		req, reqErr := http.NewRequestWithContext(ctx, "POST", parsedURLtransport.String(), bytes.NewReader(payload))
		if reqErr != nil {
			p.Log().Error("", "Method", "setAVTransportSoapCall", "Action", action+" Prepare POST", "error", reqErr)
			return 0, nil, fmt.Errorf("setAVTransportSoapCall POST error: %w", reqErr)
		}

		req.Header = http.Header{
			"SOAPAction":   []string{`"urn:schemas-upnp-org:service:AVTransport:1#SetAVTransportURI"`},
			"Content-Type": []string{`text/xml; charset="utf-8"`},
			"Connection":   []string{"close"},
		}

		headerBytesReq, reqErr := json.Marshal(req.Header)
		if reqErr != nil {
			p.Log().Error("", "Method", "setAVTransportSoapCall", "Action", action+" Header Marshaling", "error", reqErr)
			return 0, nil, fmt.Errorf("setAVTransportSoapCall Request Marshaling error: %w", reqErr)
		}

		p.Log().Debug(string(payload), "Method", "setAVTransportSoapCall", "Action", action+" Request", "Headers", json.RawMessage(headerBytesReq))

		res, reqErr := p.doSOAPRequestWithMPostFallback(client, req, payload, "setAVTransportSoapCall")
		if reqErr != nil {
			p.Log().Error("", "Method", "setAVTransportSoapCall", "Action", action+" Do POST", "error", reqErr)
			return 0, nil, fmt.Errorf("setAVTransportSoapCall Do POST error: %w", reqErr)
		}
		defer res.Body.Close()

		resBytes, reqErr := readCapped(res.Body, maxSOAPResponseBody)
		if reqErr != nil {
			p.Log().Error("", "Method", "setAVTransportSoapCall", "Action", action+" Readall", "error", reqErr)
			return 0, nil, fmt.Errorf("setAVTransportSoapCall Failed to read response: %w", reqErr)
		}

		headerBytesRes, reqErr := json.Marshal(res.Header)
		if reqErr != nil {
			p.Log().Error("", "Method", "setAVTransportSoapCall", "Action", action+" Header Marshaling #2", "error", reqErr)
			return 0, nil, fmt.Errorf("setAVTransportSoapCall Response Marshaling error: %w", reqErr)
		}

		p.Log().Debug(string(resBytes), "Method", "setAVTransportSoapCall", "Action", action+" Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

		return res.StatusCode, resBytes, nil
	}

	sendWithRetries := func(payload []byte, action string, attempts int) (int, []byte, error) {
		var (
			lastErr  error
			status   int
			resBytes []byte
		)

		for i := 1; i <= attempts; i++ {
			attemptAction := fmt.Sprintf("%s Attempt %d/%d", action, i, attempts)
			status, resBytes, lastErr = send(payload, attemptAction)
			if lastErr == nil {
				return status, resBytes, nil
			}

			if i < attempts {
				p.Log().Debug("Retrying after transport-level failure", "Method", "setAVTransportSoapCall", "Action", attemptAction+" Retry", "error", lastErr)
			}
		}

		return status, resBytes, lastErr
	}

	trySetAVTransport := func() (int, []byte, error) {
		statusCode, resBytes, err := sendWithRetries(xmlData, "Standard", 2)
		switch {
		case err != nil:
			p.Log().Debug("Retrying after standard SetAVTransportURI failure", "Method", "setAVTransportSoapCall", "Action", "Legacy DIDL Metadata Retry")
		case shouldRetrySetAVTransportLegacyMetadata(statusCode, resBytes):
		case !isHTTPSuccess(statusCode):
			return statusCode, resBytes, fmt.Errorf("setAVTransportSoapCall HTTP status %d", statusCode)
		default:
			return statusCode, resBytes, nil
		}

		p.Log().Debug("Retrying SetAVTransportURI with compatibility metadata encoding", "Method", "setAVTransportSoapCall", "Action", "Legacy DIDL Metadata Retry")

		xmlDataCompat, buildErr := setAVTransportSoapBuildWithCompatContext(ctx, p, true)
		if buildErr != nil {
			p.Log().Error("", "Method", "setAVTransportSoapCall", "Action", "setAVTransportSoapBuildWithCompat", "error", buildErr)
			return statusCode, resBytes, fmt.Errorf("setAVTransportSoapCall compat soap build error: %w", buildErr)
		}

		compatStatusCode, compatResBytes, compatErr := sendWithRetries(xmlDataCompat, "Compat", 2)
		if compatErr != nil {
			if err != nil {
				return compatStatusCode, compatResBytes, fmt.Errorf("setAVTransportSoapCall standard and compat failed: standard=%w, compat=%v", err, compatErr)
			}
			return compatStatusCode, compatResBytes, compatErr
		}

		if !isHTTPSuccess(compatStatusCode) {
			if err != nil {
				return compatStatusCode, compatResBytes, fmt.Errorf("setAVTransportSoapCall standard and compat failed: standard=%w, compat status=%d", err, compatStatusCode)
			}
			return compatStatusCode, compatResBytes, fmt.Errorf("setAVTransportSoapCall compat HTTP status %d", compatStatusCode)
		}

		return compatStatusCode, compatResBytes, nil
	}

	statusCode, resBytes, err := trySetAVTransport()
	if err == nil {
		return nil
	}

	if !shouldRetrySetAVTransportAfterStop(statusCode, resBytes) {
		return err
	}

	p.Log().Debug("Retrying SetAVTransportURI after Stop due to transition-not-available fault", "Method", "setAVTransportSoapCall", "Action", "Stop Before Retry")

	if stopErr := p.PlayPauseStopSoapCallContext(ctx, "Stop"); stopErr != nil {
		return fmt.Errorf("setAVTransportSoapCall stop before retry error: %w", stopErr)
	}

	_, _, err = trySetAVTransport()
	if err != nil {
		return err
	}

	return nil
}

func (p *TVPayload) setNextAVTransportSoapCall(clear bool) error {
	return p.setNextAVTransportSoapCallContext(p.Context(), clear)
}

func (p *TVPayload) setNextAVTransportSoapCallContext(ctx context.Context, clear bool) error {
	if ctx == nil {
		ctx = p.Context()
	}

	parsedURLtransport, err := url.Parse(p.ControlURL)
	if err != nil {
		p.Log().Error("", "Method", "setNextAVTransportSoapCall", "Action", "URL Parse", "error", err)
		return fmt.Errorf("setNextAVTransportSoapCall parse error: %w", err)
	}

	xmlData, err := setNextAVTransportSoapBuildContext(ctx, p, clear)
	if err != nil {
		p.Log().Error("", "Method", "setNextAVTransportSoapCall", "Action", "setNextAVTransportSoapBuild", "error", err)
		return fmt.Errorf("setNextAVTransportSoapCall soap build error: %w", err)
	}

	client := p.httpClient(parsedURLtransport)

	req, err := http.NewRequestWithContext(ctx, "POST", parsedURLtransport.String(), bytes.NewReader(xmlData))
	if err != nil {
		p.Log().Error("", "Method", "setNextAVTransportSoapCall", "Action", "Prepare POST", "error", err)
		return fmt.Errorf("setNextAVTransportSoapCall POST error: %w", err)
	}

	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:AVTransport:1#SetNextAVTransportURI"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "setNextAVTransportSoapCall", "Action", "Header Marshaling", "error", err)
		return fmt.Errorf("setNextAVTransportSoapCall Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlData), "Method", "setNextAVTransportSoapCall", "Action", "Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlData, "setNextAVTransportSoapCall")
	if err != nil {
		p.Log().Error("", "Method", "setNextAVTransportSoapCall", "Action", "Do POST", "error", err)
		return fmt.Errorf("setNextAVTransportSoapCall Do POST error: %w", err)
	}
	defer res.Body.Close()

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "setNextAVTransportSoapCall", "Action", "Readall", "error", err)
		return fmt.Errorf("setNextAVTransportSoapCall Failed to read response: %w", err)
	}

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "setNextAVTransportSoapCall", "Action", "Header Marshaling #2", "error", err)
		return fmt.Errorf("setNextAVTransportSoapCall Response Marshaling error: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "setNextAVTransportSoapCall", "Action", "Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	return validateSOAPResponse(res.StatusCode, resBytes)
}

// PlayPauseStopSoapCall builds and sends the AVTransport actions for Play Pause and Stop.
func (p *TVPayload) PlayPauseStopSoapCall(action string) error {
	return p.PlayPauseStopSoapCallContext(p.Context(), action)
}

func (p *TVPayload) PlayPauseStopSoapCallContext(ctx context.Context, action string) error {
	if ctx == nil {
		ctx = p.Context()
	}

	parsedURLtransport, err := url.Parse(p.ControlURL)
	if err != nil {
		p.Log().Error("", "Method", "AVTransportActionSoapCall", "Action", "URL Parse", "error", err)
		return fmt.Errorf("AVTransportActionSoapCall parse error: %w", err)
	}

	var xmlData []byte
	retry := false

	switch action {
	case "Play":
		xmlData, err = playSoapBuild()
	case "Stop":
		xmlData, err = stopSoapBuild()
		retry = true
	case "Pause":
		xmlData, err = pauseSoapBuild()
	}
	if err != nil {
		p.Log().Error("", "Method", "AVTransportActionSoapCall", "Action", "Action Error", "error", err)
		return fmt.Errorf("AVTransportActionSoapCall action error: %w", err)
	}

	client := p.httpClient(parsedURLtransport)

	switch {
	case retry:
		client = p.retryableHTTPClient(parsedURLtransport, 3)
	case action == "Play":
		client = withResponseTimeout(client, playResponseTimeout)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", parsedURLtransport.String(), bytes.NewReader(xmlData))
	if err != nil {
		p.Log().Error("", "Method", "AVTransportActionSoapCall", "Action", "Prepare POST", "error", err)
		return fmt.Errorf("AVTransportActionSoapCall POST error: %w", err)
	}

	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:AVTransport:1#` + action + `"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "AVTransportActionSoapCall", "Action", "Header Marshaling", "error", err)
		return fmt.Errorf("AVTransportActionSoapCall Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlData), "Method", "AVTransportActionSoapCall", "Action", action+" Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlData, "AVTransportActionSoapCall")
	if err != nil {
		if action == "Play" && isTimeout(err) && p.rendererStarted(ctx) {
			p.Log().Debug("Play reply timed out but renderer started", "Method", "AVTransportActionSoapCall", "Action", "Play Timeout Recovered", "error", err)
			return nil
		}
		p.Log().Error("", "Method", "AVTransportActionSoapCall", "Action", "Do POST", "error", err)
		return fmt.Errorf("AVTransportActionSoapCall Do POST error: %w", err)
	}
	defer res.Body.Close()

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "AVTransportActionSoapCall", "Action", "Readall", "error", err)
		return fmt.Errorf("AVTransportActionSoapCall Failed to read response: %w", err)
	}

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "AVTransportActionSoapCall", "Action", "Header Marshaling #2", "error", err)
		return fmt.Errorf("AVTransportActionSoapCall Response Marshaling error: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "AVTransportActionSoapCall", "Action", action+" Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	return nil
}

func isTimeout(err error) bool {
	var ne interface{ Timeout() bool }
	return errors.As(err, &ne) && ne.Timeout()
}

// rendererStarted reports whether the renderer is playing or about to play,
// for renderers that act on Play but never answer it in time.
func (p *TVPayload) rendererStarted(ctx context.Context) bool {
	info, err := p.GetTransportInfoContext(ctx)
	if err != nil || len(info) == 0 {
		return false
	}
	switch info[0] {
	case "PLAYING", "TRANSITIONING":
		return true
	}
	return false
}

// SeekSoapCall builds and sends the AVTransport actions for Seek.
func (p *TVPayload) SeekSoapCall(reltime string) error {
	return p.SeekSoapCallContext(p.Context(), reltime)
}

func (p *TVPayload) SeekSoapCallContext(ctx context.Context, reltime string) error {
	if ctx == nil {
		ctx = p.Context()
	}

	parsedURLtransport, err := url.Parse(p.ControlURL)
	if err != nil {
		p.Log().Error("", "Method", "SeekSoapCall", "Action", "URL Parse", "error", err)
		return fmt.Errorf("SeekSoapCall parse error: %w", err)
	}

	var xmlData []byte

	xmlData, err = seekSoapBuild(reltime)
	if err != nil {
		p.Log().Error("", "Method", "SeekSoapCall", "Action", "Action Error", "error", err)
		return fmt.Errorf("SeekSoapCall action error: %w", err)
	}

	client := p.httpClient(parsedURLtransport)

	req, err := http.NewRequestWithContext(ctx, "POST", parsedURLtransport.String(), bytes.NewReader(xmlData))
	if err != nil {
		p.Log().Error("", "Method", "SeekSoapCall", "Action", "Prepare POST", "error", err)
		return fmt.Errorf("SeekSoapCall POST error: %w", err)
	}

	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:AVTransport:1#Seek"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "SeekSoapCall", "Action", "Header Marshaling", "error", err)
		return fmt.Errorf("SeekSoapCall Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlData), "Method", "SeekSoapCall", "Action", "Seek Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlData, "SeekSoapCall")
	if err != nil {
		p.Log().Error("", "Method", "SeekSoapCall", "Action", "Do POST", "error", err)
		return fmt.Errorf("SeekSoapCall Do POST error: %w", err)
	}
	defer res.Body.Close()

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "SeekSoapCall", "Action", "Readall", "error", err)
		return fmt.Errorf("SeekSoapCall Failed to read response: %w", err)
	}

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "SeekSoapCall", "Action", "Header Marshaling #2", "error", err)
		return fmt.Errorf("SeekSoapCall Response Marshaling error: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "SeekSoapCall", "Action", "Seek Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("SeekSoapCall: %w %d: %s", ErrSOAPStatus, res.StatusCode, strings.TrimSpace(string(resBytes)))
	}

	return nil
}

// SubscribeSoapCall send a SUBSCRIBE request to the DMR device.
// If we explicitly pass the UUID, then we refresh it instead.
func (p *TVPayload) SubscribeSoapCall(uuidInput string) error {
	return p.SubscribeSoapCallContext(p.Context(), uuidInput)
}

func (p *TVPayload) SubscribeSoapCallContext(ctx context.Context, uuidInput string) error {
	if ctx == nil {
		ctx = p.Context()
	}

	p.deleteTimer(uuidInput)

	parsedURLcontrol, err := url.Parse(p.EventURL)
	if err != nil {
		p.Log().Error("", "Method", "SubscribeSoapCall", "Action", "URL Parse #1", "error", err)
		return fmt.Errorf("SubscribeSoapCall #1 parse error: %w", err)
	}

	parsedURLcallback, err := url.Parse(p.CallbackURL)
	if err != nil {
		p.Log().Error("", "Method", "SubscribeSoapCall", "Action", "URL Parse #2", "error", err)
		return fmt.Errorf("SubscribeSoapCall #2 parse error: %w", err)
	}

	client := p.retryableHTTPClient(parsedURLcontrol, 3)

	req, err := http.NewRequestWithContext(ctx, "SUBSCRIBE", parsedURLcontrol.String(), nil)
	if err != nil {
		p.Log().Error("", "Method", "SubscribeSoapCall", "Action", "Prepare SUBSCRIBE", "error", err)
		return fmt.Errorf("SubscribeSoapCall SUBSCRIBE error: %w", err)
	}

	var headers http.Header
	if uuidInput == "" {
		headers = http.Header{
			"USER-AGENT": []string{runtime.GOOS + "  UPnP/1.1 " + "Go2TV"},
			"CALLBACK":   []string{"<" + parsedURLcallback.String() + ">"},
			"NT":         []string{"upnp:event"},
			"TIMEOUT":    []string{"Second-300"},
			"Connection": []string{"close"},
		}
	} else {
		headers = http.Header{
			"SID":        []string{"uuid:" + uuidInput},
			"TIMEOUT":    []string{"Second-300"},
			"Connection": []string{"close"},
		}
	}
	req.Header = headers
	req.Header.Del("User-Agent")

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "SubscribeSoapCall", "Action", "Header Marshaling", "error", err)
		return fmt.Errorf("SubscribeSoapCall Request Marshaling error: %w", err)
	}

	p.Log().Debug("", "Method", "SubscribeSoapCall", "Action", "Subscribe Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := client.Do(req)
	if err != nil {
		p.Log().Error("", "Method", "SubscribeSoapCall", "Action", "Do SUBSCRIBE", "error", err)
		return fmt.Errorf("SubscribeSoapCall Do SUBSCRIBE error: %w", err)
	}
	defer res.Body.Close()

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "SubscribeSoapCall", "Action", "Readall", "error", err)
		return fmt.Errorf("SubscribeSoapCall Failed to read response: %w", err)
	}

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "SubscribeSoapCall", "Action", "Header Marshaling #2", "error", err)
		return fmt.Errorf("SubscribeSoapCall Response Marshaling error: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "SubscribeSoapCall", "Action", "Subscribe Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	if res.Status != "200 OK" {
		if uuidInput != "" {
			// We're calling the unsubscribe method to make sure
			// we clean up any remaining states for the specific
			// uuid. The actual UNSUBSCRIBE request to the media
			// renderer may still fail with error 412, but it's fine.
			_ = p.UnsubscribeSoapCallContext(ctx, uuidInput)
		}
		return nil
	}

	if len(res.Header["Sid"]) == 0 {
		// This should be an impossible case
		return nil
	}

	var uuid string

	uuid = res.Header["Sid"][0]
	uuid = strings.TrimLeft(uuid, "[")
	uuid = strings.TrimLeft(uuid, "]")
	uuid = strings.TrimPrefix(uuid, "uuid:")

	// We don't really need to initialize or set
	// the State if we're just refreshing the uuid.
	if uuidInput == "" {
		p.CreateMRstate(uuid)
	}

	timeoutReply := "300"
	if len(res.Header["Timeout"]) > 0 {
		timeoutReply = strings.TrimPrefix(res.Header["Timeout"][0], "Second-")
	}

	p.RefreshLoopUUIDSoapCall(uuid, timeoutReply)

	return nil
}

// UnsubscribeSoapCall sends an UNSUBSCRIBE request to the DMR device
// and cleans up any stored states for the provided UUID.
func (p *TVPayload) UnsubscribeSoapCall(uuid string) error {
	return p.UnsubscribeSoapCallContext(p.Context(), uuid)
}

func (p *TVPayload) UnsubscribeSoapCallContext(ctx context.Context, uuid string) error {
	if ctx == nil {
		ctx = p.Context()
	}

	p.DeleteMRstate(uuid)

	parsedURLcontrol, err := url.Parse(p.EventURL)
	if err != nil {
		return fmt.Errorf("UnsubscribeSoapCall parse error: %w", err)
	}

	client := p.httpClient(parsedURLcontrol)

	req, err := http.NewRequestWithContext(ctx, "UNSUBSCRIBE", parsedURLcontrol.String(), nil)
	if err != nil {
		return fmt.Errorf("UnsubscribeSoapCall UNSUBSCRIBE error: %w", err)
	}

	req.Header = http.Header{
		"SID":        []string{"uuid:" + uuid},
		"Connection": []string{"close"},
	}

	req.Header.Del("User-Agent")

	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("UnsubscribeSoapCall Do UNSUBSCRIBE error: %w", err)
	}
	defer res.Body.Close()

	io.Copy(io.Discard, res.Body)

	return nil
}

// RefreshLoopUUIDSoapCall refreshes the UUID.
func (p *TVPayload) RefreshLoopUUIDSoapCall(uuid, timeout string) {
	triggerTime := 5
	timeoutInt, err := strconv.Atoi(timeout)
	if err != nil {
		return
	}

	// Refresh token after Timeout / 2 seconds.
	if timeoutInt > 20 {
		triggerTime = timeoutInt / 5
	}
	triggerTimefunc := time.Duration(triggerTime) * time.Second

	f := p.refreshLoopUUIDAsyncSoapCall(uuid)
	timer := time.AfterFunc(triggerTimefunc, f)
	p.setTimer(uuid, timer)
}

func (p *TVPayload) deleteTimer(uuid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.CurrentTimers, uuid)
}

func (p *TVPayload) setTimer(uuid string, timer *time.Timer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.CurrentTimers[uuid] = timer
}

func (p *TVPayload) stopAndClearTimers() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for uuid, timer := range p.CurrentTimers {
		timer.Stop()
		delete(p.CurrentTimers, uuid)
	}
}

func (p *TVPayload) refreshLoopUUIDAsyncSoapCall(uuid string) func() {
	return func() {
		_ = p.SubscribeSoapCall(uuid)
	}
}

// GetMuteSoapCall sends a SOAP request to the TV to get the current mute status.
// It constructs the SOAP request, sends it to the TV, and parses the response.
func (p *TVPayload) GetMuteSoapCall() (string, error) {
	ctx := p.Context()

	parsedRenderingControlURL, err := url.Parse(p.RenderingControlURL)
	if err != nil {
		p.Log().Error("", "Method", "GetMuteSoapCall", "Action", "URL Parse", "error", err)
		return "", fmt.Errorf("GetMuteSoapCall parse error: %w", err)
	}

	var xmlbuilder []byte

	xmlbuilder, err = getMuteSoapBuild()
	if err != nil {
		p.Log().Error("", "Method", "GetMuteSoapCall", "Action", "Build", "error", err)
		return "", fmt.Errorf("GetMuteSoapCall build error: %w", err)
	}

	client := p.httpClient(parsedRenderingControlURL)
	req, err := http.NewRequestWithContext(ctx, "POST", parsedRenderingControlURL.String(), bytes.NewReader(xmlbuilder))
	if err != nil {
		p.Log().Error("", "Method", "GetMuteSoapCall", "Action", "Prepare POST", "error", err)
		return "", fmt.Errorf("GetMuteSoapCall POST error: %w", err)
	}

	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:RenderingControl:1#GetMute"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetMuteSoapCall", "Action", "Header Marshaling", "error", err)
		return "", fmt.Errorf("GetMuteSoapCall Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlbuilder), "Method", "GetMuteSoapCall", "Action", "Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlbuilder, "GetMuteSoapCall")
	if err != nil {
		return "", fmt.Errorf("GetMuteSoapCall Do POST error: %w", err)
	}
	defer res.Body.Close()

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		return "", fmt.Errorf("GetMuteSoapCall Failed to read response: %w", err)
	}
	var respGetMute getMuteRespBody
	if err = xml.Unmarshal(resBytes, &respGetMute); err != nil {
		p.Log().Error("", "Method", "GetMuteSoapCall", "Action", "XML Decode", "error", err)
		return "", fmt.Errorf("GetMuteSoapCall XML Decode error: %w", err)
	}

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetMuteSoapCall", "Action", "Header Marshaling #2", "error", err)
		return "", fmt.Errorf("GetMuteSoapCall Response Marshaling error: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "GetMuteSoapCall", "Action", "Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	return respGetMute.Body.GetMuteResponse.CurrentMute, nil
}

// SetMuteSoapCall sends a SOAP request to set the mute state of the TV.
// It constructs the SOAP request, sets the necessary headers, and sends the request to the TV's RenderingControlURL.
// The function logs the request and response details for debugging purposes.
func (p *TVPayload) SetMuteSoapCall(number string) error {
	return p.SetMuteSoapCallContext(p.Context(), number)
}

func (p *TVPayload) SetMuteSoapCallContext(ctx context.Context, number string) error {
	if ctx == nil {
		ctx = p.Context()
	}

	parsedRenderingControlURL, err := url.Parse(p.RenderingControlURL)
	if err != nil {
		p.Log().Error("", "Method", "SetMuteSoapCall", "Action", "URL Parse", "error", err)
		return fmt.Errorf("SetMuteSoapCall parse error: %w", err)
	}

	var xmlbuilder []byte

	xmlbuilder, err = setMuteSoapBuild(number)
	if err != nil {
		p.Log().Error("", "Method", "SetMuteSoapCall", "Action", "Build", "error", err)
		return fmt.Errorf("SetMuteSoapCall build error: %w", err)
	}

	client := p.httpClient(parsedRenderingControlURL)
	req, err := http.NewRequestWithContext(ctx, "POST", parsedRenderingControlURL.String(), bytes.NewReader(xmlbuilder))
	if err != nil {
		p.Log().Error("", "Method", "SetMuteSoapCall", "Action", "Prepare POST", "error", err)
		return fmt.Errorf("SetMuteSoapCall POST error: %w", err)
	}

	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:RenderingControl:1#SetMute"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "SetMuteSoapCall", "Action", "Header Marshaling", "error", err)
		return fmt.Errorf("SetMuteSoapCall Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlbuilder), "Method", "SetMuteSoapCall", "Action", "Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlbuilder, "SetMuteSoapCall")
	if err != nil {
		return fmt.Errorf("SetMuteSoapCall Do POST error: %w", err)
	}
	defer res.Body.Close()

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "SetMuteSoapCall", "Action", "Header Marshaling #2", "error", err)
		return fmt.Errorf("SetMuteSoapCall Response Marshaling error: %w", err)
	}

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "SetMuteSoapCall", "Action", "Readall", "error", err)
		return fmt.Errorf("SetMuteSoapCall Failed to read response: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "SetMuteSoapCall", "Action", "Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	return nil
}

// GetVolumeSoapCall returns tue volume level for our device.
func (p *TVPayload) GetVolumeSoapCall() (int, error) {
	return p.GetVolumeSoapCallContext(p.Context())
}

func (p *TVPayload) GetVolumeSoapCallContext(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = p.Context()
	}

	parsedRenderingControlURL, err := url.Parse(p.RenderingControlURL)
	if err != nil {
		p.Log().Error("", "Method", "GetVolumeSoapCall", "Action", "URL Parse", "error", err)
		return 0, fmt.Errorf("GetVolumeSoapCall parse error: %w", err)
	}

	var xmlbuilder []byte

	xmlbuilder, err = getVolumeSoapBuild()
	if err != nil {
		p.Log().Error("", "Method", "GetVolumeSoapCall", "Action", "Build", "error", err)
		return 0, fmt.Errorf("GetVolumeSoapCall build error: %w", err)
	}

	client := p.httpClient(parsedRenderingControlURL)
	req, err := http.NewRequestWithContext(ctx, "POST", parsedRenderingControlURL.String(), bytes.NewReader(xmlbuilder))
	if err != nil {
		p.Log().Error("", "Method", "GetVolumeSoapCall", "Action", "Prepare POST", "error", err)
		return 0, fmt.Errorf("GetVolumeSoapCall POST error: %w", err)
	}

	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:RenderingControl:1#GetVolume"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetVolumeSoapCall", "Action", "Header Marshaling", "error", err)
		return 0, fmt.Errorf("GetVolumeSoapCall Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlbuilder), "Method", "GetVolumeSoapCall", "Action", "Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlbuilder, "GetVolumeSoapCall")
	if err != nil {
		p.Log().Error("", "Method", "GetVolumeSoapCall", "Action", "Do POST", "error", err)
		return 0, fmt.Errorf("GetVolumeSoapCall Do POST error: %w", err)
	}
	defer res.Body.Close()

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		return 0, fmt.Errorf("GetVolumeSoapCall Failed to read response: %w", err)
	}
	var respGetVolume getVolumeRespBody
	if err = xml.Unmarshal(resBytes, &respGetVolume); err != nil {
		p.Log().Error("", "Method", "GetVolumeSoapCall", "Action", "XML Decode", "error", err)
		return 0, fmt.Errorf("GetVolumeSoapCall XML Decode error: %w", err)
	}

	intVolume, err := strconv.Atoi(respGetVolume.Body.GetVolumeResponse.CurrentVolume)
	if err != nil {
		p.Log().Error("", "Method", "GetVolumeSoapCall", "Action", "Parse Volume", "error", err)
		return 0, fmt.Errorf("GetVolumeSoapCall failed to parse volume value: %w", err)
	}

	if intVolume < 0 {
		intVolume = 0
	}

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetVolumeSoapCall", "Action", "Header Marshaling #2", "error", err)
		return 0, fmt.Errorf("GetVolumeSoapCall Response Marshaling error: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "GetVolumeSoapCall", "Action", "Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	return intVolume, nil
}

// SetVolumeSoapCall sets the desired volume level.
func (p *TVPayload) SetVolumeSoapCall(v string) error {
	return p.SetVolumeSoapCallContext(p.Context(), v)
}

func (p *TVPayload) SetVolumeSoapCallContext(ctx context.Context, v string) error {
	if ctx == nil {
		ctx = p.Context()
	}

	parsedRenderingControlURL, err := url.Parse(p.RenderingControlURL)
	if err != nil {
		p.Log().Error("", "Method", "SetVolumeSoapCall", "Action", "URL Parse", "error", err)
		return fmt.Errorf("SetVolumeSoapCall parse error: %w", err)
	}

	var xmlbuilder []byte

	xmlbuilder, err = setVolumeSoapBuild(v)
	if err != nil {
		p.Log().Error("", "Method", "SetVolumeSoapCall", "Action", "Build", "error", err)
		return fmt.Errorf("SetVolumeSoapCall build error: %w", err)
	}

	client := p.httpClient(parsedRenderingControlURL)
	req, err := http.NewRequestWithContext(ctx, "POST", parsedRenderingControlURL.String(), bytes.NewReader(xmlbuilder))
	if err != nil {
		p.Log().Error("", "Method", "SetVolumeSoapCall", "Action", "Prepare POST", "error", err)
		return fmt.Errorf("SetVolumeSoapCall POST error: %w", err)
	}

	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:RenderingControl:1#SetVolume"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "SetVolumeSoapCall", "Action", "Header Marshaling", "error", err)
		return fmt.Errorf("SetVolumeSoapCall Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlbuilder), "Method", "SetVolumeSoapCall", "Action", "Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlbuilder, "SetVolumeSoapCall")
	if err != nil {
		return fmt.Errorf("SetVolumeSoapCall Do POST error: %w", err)
	}
	defer res.Body.Close()

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "SetVolumeSoapCall", "Action", "Header Marshaling #2", "error", err)
		return fmt.Errorf("SetVolumeSoapCall Response Marshaling error: %w", err)
	}

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "SetVolumeSoapCall", "Action", "Readall", "error", err)
		return fmt.Errorf("SetVolumeSoapCall Failed to read response: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "SetVolumeSoapCall", "Action", "Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	return nil
}

// GetProtocolInfo retrieves the protocol information from the device.
// It constructs a SOAP request, sends it to the device, and processes the response.
func (p *TVPayload) GetProtocolInfo() error {
	return p.GetProtocolInfoContext(p.Context())
}

func (p *TVPayload) GetProtocolInfoContext(ctx context.Context) error {
	if ctx == nil {
		ctx = p.Context()
	}

	if p.ConnectionManagerURL == "" {
		p.Log().Debug("Skipping GetProtocolInfo; no ConnectionManager URL", "Method", "GetProtocolInfo")
		return nil
	}

	xmlbuilder, err := getProtocolInfoSoapBuild()
	if err != nil {
		p.Log().Error("", "Method", "GetProtocolInfo", "Action", "Build", "error", err)
		return fmt.Errorf("GetProtocolInfo build error: %w", err)
	}

	parsedConnectionManagerURL, parseErr := url.Parse(p.ConnectionManagerURL)
	if parseErr != nil {
		return fmt.Errorf("GetProtocolInfo parse error: %w", parseErr)
	}
	client := p.httpClient(parsedConnectionManagerURL)
	req, err := http.NewRequestWithContext(ctx, "POST", p.ConnectionManagerURL, bytes.NewReader(xmlbuilder))
	if err != nil {
		p.Log().Error("", "Method", "GetProtocolInfo", "Action", "Prepare POST", "error", err)
		return fmt.Errorf("GetProtocolInfo prepare POST error: %w", err)
	}

	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:ConnectionManager:1#GetProtocolInfo"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetProtocolInfo", "Action", "Header Marshaling failed <ignoring>", "error", err)
		return nil
	}

	p.Log().Debug(string(xmlbuilder), "Method", "GetProtocolInfo", "Action", "Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlbuilder, "GetProtocolInfo")
	if err != nil {
		p.Log().Error("", "Method", "GetProtocolInfo", "Action", "Do POST failed <ignoring>", "error", err)
		return nil
	}
	defer res.Body.Close()

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetProtocolInfo", "Action", "Header Marshaling #2 failed <ignoring>", "error", err)
		return nil
	}

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "GetProtocolInfo", "Action", "Readall failed <ignoring>", "error", err)
		return nil
	}

	p.Log().Debug(string(resBytes), "Method", "GetProtocolInfo", "Action", "Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	wireMediaType := utils.DLNAResourceMediaType(p.MediaType, p.Transcode)
	if err := parseProtocolInfo(resBytes, wireMediaType); err != nil {
		p.Log().Error("Media compatibility check failed", "Method", "GetProtocolInfo",
			"MediaType", p.MediaType, "WireMediaType", wireMediaType,
			"Transcode", p.Transcode, "MediaPath", p.MediaPath, "error", err)
		return fmt.Errorf("GetProtocolInfo Selected device does not support the media type %q: %w", wireMediaType, err)
	}

	return nil
}

// Gapless requests our device's media info and returns the Next URI.
func (p *TVPayload) Gapless() (string, error) {
	info, err := p.GetMediaInfoContext(nil)
	return info.NextURI, err
}

// MediaInfo identifies the current resource and the staged gapless resource.
type MediaInfo struct {
	CurrentURI string
	NextURI    string
}

// GetMediaInfoContext keeps monitoring deadlines separate from playback lifetime.
func (p *TVPayload) GetMediaInfoContext(ctx context.Context) (MediaInfo, error) {
	if p == nil {
		return MediaInfo{}, errors.New("Gapless, nil tvdata")
	}

	if ctx == nil {
		ctx = p.Context()
	}

	parsedURLtransport, err := url.Parse(p.ControlURL)
	if err != nil {
		p.Log().Error("", "Method", "Gapless", "Action", "URL Parse", "error", err)
		return MediaInfo{}, fmt.Errorf("Gapless parse error: %w", err)
	}

	var xmlbuilder []byte

	xmlbuilder, err = getMediaInfoSoapBuild()
	if err != nil {
		p.Log().Error("", "Method", "Gapless", "Action", "Build", "error", err)
		return MediaInfo{}, fmt.Errorf("Gapless build error: %w", err)
	}

	client := p.httpClient(parsedURLtransport)
	req, err := http.NewRequestWithContext(ctx, "POST", parsedURLtransport.String(), bytes.NewReader(xmlbuilder))
	if err != nil {
		p.Log().Error("", "Method", "Gapless", "Action", "Prepare POST", "error", err)
		return MediaInfo{}, fmt.Errorf("Gapless POST error: %w", err)
	}
	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:AVTransport:1#GetMediaInfo"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "Gapless", "Action", "Header Marshaling", "error", err)
		return MediaInfo{}, fmt.Errorf("Gapless Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlbuilder), "Method", "Gapless", "Action", "Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlbuilder, "Gapless")
	if err != nil {
		return MediaInfo{}, fmt.Errorf("Gapless Do POST error: %w", err)
	}
	defer res.Body.Close()

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "Gapless", "Action", "Header Marshaling #2", "error", err)
		return MediaInfo{}, fmt.Errorf("Gapless Response Marshaling error: %w", err)
	}

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "Gapless", "Action", "Readall", "error", err)
		return MediaInfo{}, fmt.Errorf("Gapless Failed to read response: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "Gapless", "Action", "Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	if err := validateSOAPResponse(res.StatusCode, resBytes); err != nil {
		return MediaInfo{}, err
	}
	var respMedialInfo getMediaInfoResponse

	if err := xml.Unmarshal(resBytes, &respMedialInfo); err != nil {
		p.Log().Error("", "Method", "Gapless", "Action", "Unmarshal", "error", err)
		return MediaInfo{}, fmt.Errorf("Gapless Failed to unmarshal response: %w", err)
	}

	r := respMedialInfo.Body.GetMediaInfoResponse
	if r.XMLName.Local != "GetMediaInfoResponse" {
		return MediaInfo{}, errors.New("missing GetMediaInfoResponse")
	}
	return MediaInfo{CurrentURI: r.CurrentURI, NextURI: r.NextURI}, nil
}

// GetTransportInfo retrieves the transport information from the TV device.
// It returns a slice of strings containing the current transport state, status, and speed, or an error if the operation fails.
func (p *TVPayload) GetTransportInfo() ([]string, error) {
	return p.GetTransportInfoContext(nil)
}

// GetTransportInfoContext allows startup polling to stop without canceling
// the media stream or subscription renewals.
func (p *TVPayload) GetTransportInfoContext(ctx context.Context) ([]string, error) {
	if p == nil {
		return nil, errors.New("GetTransportInfo, nil tvdata")
	}

	if ctx == nil {
		ctx = p.Context()
	}

	parsedURLtransport, err := url.Parse(p.ControlURL)
	if err != nil {
		p.Log().Error("", "Method", "GetTransportInfo", "Action", "URL Parse", "error", err)
		return nil, fmt.Errorf("GetTransportInfo parse error: %w", err)
	}

	var xmlbuilder []byte

	xmlbuilder, err = getTransportInfoSoapBuild()
	if err != nil {
		p.Log().Error("", "Method", "GetTransportInfo", "Action", "Build", "error", err)
		return nil, fmt.Errorf("GetTransportInfo build error: %w", err)
	}

	client := p.httpClient(parsedURLtransport)
	req, err := http.NewRequestWithContext(ctx, "POST", parsedURLtransport.String(), bytes.NewReader(xmlbuilder))
	if err != nil {
		p.Log().Error("", "Method", "GetTransportInfo", "Action", "Prepare POST", "error", err)
		return nil, fmt.Errorf("GetTransportInfo POST error: %w", err)
	}
	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:AVTransport:1#GetTransportInfo"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetTransportInfo", "Action", "Header Marshaling", "error", err)
		return nil, fmt.Errorf("GetTransportInfo Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlbuilder), "Method", "GetTransportInfo", "Action", "Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlbuilder, "GetTransportInfo")
	if err != nil {
		return nil, fmt.Errorf("GetTransportInfo Do POST error: %w", err)
	}
	defer res.Body.Close()

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetTransportInfo", "Action", "Header Marshaling #2", "error", err)
		return nil, fmt.Errorf("GetTransportInfo Response Marshaling error: %w", err)
	}

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "GetTransportInfo", "Action", "Readall", "error", err)
		return nil, fmt.Errorf("GetTransportInfo Failed to read response: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "GetTransportInfo", "Action", "Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	if err := validateSOAPResponse(res.StatusCode, resBytes); err != nil {
		return nil, err
	}
	var respTransportInfo getTransportInfoResponse

	if err := xml.Unmarshal(resBytes, &respTransportInfo); err != nil {
		p.Log().Error("", "Method", "GetTransportInfo", "Action", "Unmarshal", "error", err)
		return nil, fmt.Errorf("GetTransportInfo Failed to unmarshal response: %w", err)
	}

	r := respTransportInfo.Body.GetTransportInfoResponse
	if r.XMLName.Local != "GetTransportInfoResponse" || strings.TrimSpace(r.CurrentTransportState) == "" {
		return nil, errors.New("missing transport state")
	}
	state := r.CurrentTransportState
	status := r.CurrentTransportStatus
	speed := r.CurrentSpeed

	return []string{state, status, speed}, nil
}

// GetPositionInfo retrieves the position information of the TV.
// It returns a slice of strings containing the track duration and relative time, or an error if the operation fails.
func (p *TVPayload) GetPositionInfo() ([]string, error) {
	info, err := p.GetPositionInfoContext(nil)
	if err != nil {
		return nil, err
	}
	return []string{info.TrackDuration, info.RelTime}, nil
}

// PositionInfo retains track identity so a gapless handoff can be verified.
type PositionInfo struct {
	TrackDuration string
	RelTime       string
	TrackURI      string
}

func (p *TVPayload) GetPositionInfoContext(ctx context.Context) (PositionInfo, error) {
	if p == nil {
		return PositionInfo{}, errors.New("GetPositionInfo, nil tvdata")
	}

	if ctx == nil {
		ctx = p.Context()
	}

	parsedURLtransport, err := url.Parse(p.ControlURL)
	if err != nil {
		p.Log().Error("", "Method", "GetPositionInfo", "Action", "URL Parse", "error", err)
		return PositionInfo{}, fmt.Errorf("GetPositionInfo parse error: %w", err)
	}

	var xmlbuilder []byte

	xmlbuilder, err = getPositionInfoSoapBuild()
	if err != nil {
		p.Log().Error("", "Method", "GetPositionInfo", "Action", "Build", "error", err)
		return PositionInfo{}, fmt.Errorf("GetPositionInfo build error: %w", err)
	}

	client := p.httpClient(parsedURLtransport)
	req, err := http.NewRequestWithContext(ctx, "POST", parsedURLtransport.String(), bytes.NewReader(xmlbuilder))
	if err != nil {
		p.Log().Error("", "Method", "GetPositionInfo", "Action", "Prepare POST", "error", err)
		return PositionInfo{}, fmt.Errorf("GetPositionInfo POST error: %w", err)
	}
	req.Header = http.Header{
		"SOAPAction":   []string{`"urn:schemas-upnp-org:service:AVTransport:1#GetPositionInfo"`},
		"Content-Type": []string{`text/xml; charset="utf-8"`},
		"Connection":   []string{"close"},
	}

	headerBytesReq, err := json.Marshal(req.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetPositionInfo", "Action", "Header Marshaling", "error", err)
		return PositionInfo{}, fmt.Errorf("GetPositionInfo Request Marshaling error: %w", err)
	}

	p.Log().Debug(string(xmlbuilder), "Method", "GetPositionInfo", "Action", "Request", "Headers", json.RawMessage(headerBytesReq))

	res, err := p.doSOAPRequestWithMPostFallback(client, req, xmlbuilder, "GetPositionInfo")
	if err != nil {
		return PositionInfo{}, fmt.Errorf("GetPositionInfo Do POST error: %w", err)
	}
	defer res.Body.Close()

	headerBytesRes, err := json.Marshal(res.Header)
	if err != nil {
		p.Log().Error("", "Method", "GetPositionInfo", "Action", "Header Marshaling #2", "error", err)
		return PositionInfo{}, fmt.Errorf("GetPositionInfo Response Marshaling error: %w", err)
	}

	resBytes, err := readCapped(res.Body, maxSOAPResponseBody)
	if err != nil {
		p.Log().Error("", "Method", "GetPositionInfo", "Action", "Readall", "error", err)
		return PositionInfo{}, fmt.Errorf("GetPositionInfo Failed to read response: %w", err)
	}

	p.Log().Debug(string(resBytes), "Method", "GetPositionInfo", "Action", "Response", "Status Code", strconv.Itoa(res.StatusCode), "Headers", json.RawMessage(headerBytesRes))

	if err := validateSOAPResponse(res.StatusCode, resBytes); err != nil {
		return PositionInfo{}, err
	}
	var respPositionInfo getPositionInfoResponse

	if err := xml.Unmarshal(resBytes, &respPositionInfo); err != nil {
		p.Log().Error("", "Method", "GetPositionInfo", "Action", "Unmarshal", "error", err)
		return PositionInfo{}, fmt.Errorf("GetPositionInfo Failed to unmarshal response: %w", err)
	}

	r := respPositionInfo.Body.GetPositionInfoResponse
	if r.XMLName.Local != "GetPositionInfoResponse" {
		return PositionInfo{}, errors.New("missing GetPositionInfoResponse")
	}
	return PositionInfo{TrackDuration: r.TrackDuration, RelTime: r.RelTime, TrackURI: r.TrackURI}, nil
}

// SendtoTV is a higher level method that gracefully handles the various
// states when communicating with the DMR devices.
func (p *TVPayload) SendtoTV(action string) error {
	return p.SendtoTVContext(p.Context(), action)
}

// SendtoTVContext uses ctx only for this control operation. Subscription renewal
// continues using the playback context, and retains this payload's timer/state maps.
func (p *TVPayload) SendtoTVContext(ctx context.Context, action string) error {
	if ctx == nil {
		ctx = p.Context()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if action == "ClearQueue" {
		if err := p.setNextAVTransportSoapCallContext(ctx, true); err != nil {
			return fmt.Errorf("SendtoTV setNextAVTransportSoapCall call error: %w", err)
		}
		return nil
	}

	if action == "Queue" {
		if err := p.setNextAVTransportSoapCallContext(ctx, false); err != nil {
			return fmt.Errorf("SendtoTV setNextAVTransportSoapCall call error: %w", err)
		}
		return nil
	}

	if action == "Play1" {
		if err := p.GetProtocolInfoContext(ctx); err != nil {
			return fmt.Errorf("SendtoTV getProtocolInfo call error: %w", err)
		}
		if err := p.SubscribeSoapCallContext(ctx, ""); err != nil {
			return fmt.Errorf("SendtoTV subscribe call error: %w", err)
		}
		if err := p.setAVTransportSoapCallContext(ctx); err != nil {
			return fmt.Errorf("SendtoTV set AVT Transport error: %w", err)
		}
		action = "Play"
	}

	if action == "Stop" {
		if err := p.CleanupSubscriptionsContext(ctx); err != nil {
			return fmt.Errorf("SendtoTV unsubscribe call error: %w", err)
		}
	}

	if err := p.PlayPauseStopSoapCallContext(ctx, action); err != nil {
		return fmt.Errorf("SendtoTV Play/Stop/Pause action error: %w", err)
	}

	return nil
}

// CleanupSubscriptionsContext releases callbacks and renewal timers without a
// remote Stop. Use only when transport-state polling already confirmed STOPPED.
func (p *TVPayload) CleanupSubscriptionsContext(ctx context.Context) error {
	p.stopAndClearTimers()
	defer p.stopAndClearTimers()
	var first error
	for _, sid := range p.SubscriptionIDs() {
		if err := p.UnsubscribeSoapCallContext(ctx, sid); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// UpdateMRstate updates media renderer state from an event transport state.
// Returns true when the update took place.
func (p *TVPayload) UpdateMRstate(new, uuid string) bool {
	if new == "" {
		return false
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// If the UUID is not available in p.InitialMediaRenderersStates,
	// it probably expired and there is not much we can do with it.
	// Trying to send an UNSUBSCRIBE call for that UUID will result
	// in a 412 error as per the UPNP documentation
	// https://openconnectivity.org/upnp-specs/UPnP-arch-DeviceArchitecture-v1.1.pdf
	// (page 94).
	if p.InitialMediaRenderersStates[uuid] {
		state := p.MediaRenderersStates[uuid]
		if state == nil {
			return false
		}
		state.NewState = new
		return true
	}

	return false
}

// CreateMRstate initializes the media renderer state for a given UUID.
// It locks the TVPayload to ensure thread safety, sets the initial state
// to true, and creates a new States instance for the media renderer.
func (p *TVPayload) CreateMRstate(uuid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.InitialMediaRenderersStates[uuid] = true
	p.MediaRenderersStates[uuid] = &States{}
}

// DeleteMRstate removes the media renderer state associated with the given UUID
// from both InitialMediaRenderersStates and MediaRenderersStates maps. It ensures
// that the operation is thread-safe by acquiring a lock on the TVPayload's mutex.
func (p *TVPayload) DeleteMRstate(uuid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.InitialMediaRenderersStates, uuid)
	delete(p.MediaRenderersStates, uuid)
}

// SetProcessStopTrue sets the ProcessStop field to true for the media renderer
// identified by the given UUID. It locks the TVPayload's mutex to ensure
// thread-safe access to the MediaRenderersStates map.
func (p *TVPayload) SetProcessStopTrue(uuid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state := p.MediaRenderersStates[uuid]
	if state == nil {
		return
	}

	state.ProcessStop = true
}

// GetProcessStop checks if the process stop flag is set for a given media renderer identified by the UUID.
// It returns true if the process stop flag is set, or an error if the media renderer is not in the initial state.
func (p *TVPayload) GetProcessStop(uuid string) (bool, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.InitialMediaRenderersStates[uuid] {
		state := p.MediaRenderersStates[uuid]
		if state == nil {
			return true, ErrZombieCallbacks
		}

		return state.ProcessStop, nil
	}

	return true, ErrZombieCallbacks
}

func (p *TVPayload) Log() *slog.Logger {
	if p.LogOutput != nil {
		p.initLogOnce.Do(func() {
			p.Logger = logging.NewJSON(p.LogOutput)
		})
	}

	if p.Logger == nil {
		return logging.Discard
	}
	return p.Logger
}

func parseProtocolInfo(b []byte, mt string) error {
	var respProtocolInfo protocolInfoResponse

	// We were unable to detect the media type, so we
	// should allow this to go through by default and
	// hope the DMR accepts it.
	if mt == "/" {
		return nil
	}

	if err := xml.Unmarshal(b, &respProtocolInfo); err != nil {
		return err
	}

	sink := strings.TrimSpace(respProtocolInfo.Body.GetProtocolInfoResponse.Sink)

	// We got no response from the device. Instead of just straight failing, we should
	// just let the device play our media file and hope it works.
	if sink == "" {
		return nil
	}

	for _, i := range splitProtocolInfo(sink) {
		items := strings.SplitN(strings.TrimSpace(i), ":", 4)
		// Here we hardcode check the http-get protocol. We would need to change that
		// if we were to support rtp/rtsp/udp.
		if len(items) == 4 && protocolInfoFieldMatches(items[0], "http-get") && protocolInfoFieldMatches(items[1], "*") && protocolInfoMediaCategoryMatches(items[2], mt) {
			return nil
		}
	}

	return ErrNoMatchingFileType
}

func protocolInfoFieldMatches(advertised, requested string) bool {
	advertised = strings.ToLower(strings.TrimSpace(advertised))
	requested = strings.ToLower(strings.TrimSpace(requested))
	return advertised == "*" || requested == "*" || advertised == requested
}

// protocolInfoMediaCategoryMatches is a permissive preflight check, as in 2.5.0.
// Renderers can omit playable formats or advertise alternate MIME names. Check
// only the category here; let playback determine container and codec support.
// This does not change the MIME used in HTTP headers or resource metadata.
func protocolInfoMediaCategoryMatches(advertised, requested string) bool {
	advertised = strings.ToLower(strings.TrimSpace(advertised))
	requested = strings.ToLower(strings.TrimSpace(requested))
	if advertised == "*" || requested == "*" {
		return true
	}
	advertisedCategory, _, hasSubtype := strings.Cut(advertised, "/")
	requestedCategory, _, _ := strings.Cut(requested, "/")
	return hasSubtype && advertisedCategory != "" && advertisedCategory == requestedCategory
}

func splitProtocolInfo(value string) []string {
	parts := make([]string, 0, 1)
	var part strings.Builder
	escaped := false
	for _, r := range value {
		switch {
		case escaped:
			part.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped = true
		case r == ',':
			parts = append(parts, part.String())
			part.Reset()
		default:
			part.WriteRune(r)
		}
	}
	if escaped {
		part.WriteByte('\\')
	}
	return append(parts, part.String())
}
