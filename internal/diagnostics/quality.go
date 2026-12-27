package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"tw-hls-proxy/internal/config"
)

const twitchPublicClientID = "kimne78kx3ncx6brgo4mv6wki5h1ko"

var (
	reQualityVideo = regexp.MustCompile(`VIDEO="([^"]+)"`)
	reQualityRes   = regexp.MustCompile(`RESOLUTION=([0-9]+x[0-9]+)`)
)

// QualityProbeResult captures a factual Direct-vs-Proxy comparison on a live Twitch stream.
type QualityProbeResult struct {
	Channel        string
	DirectTop      string
	DirectGeoBlock bool
	DirectRTT      time.Duration
	DirectErr      string

	ProxyTested   bool
	ProxyTop      string
	ProxyGeoBlock bool
	ProxyRTT      time.Duration
	ProxyErr      string
	Unlocked1080  bool
}

// ProbeTwitchQuality fetches a live Twitch HLS manifest directly (bypassing Windows PAC)
// and, if localProxyAddr is non-empty, through the running local tw-hls-proxy server.
func ProbeTwitchQuality(ctx context.Context, localProxyAddr, profile string, timeout time.Duration) QualityProbeResult {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	res := QualityProbeResult{}

	directCli := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             nil, // Bypass system PAC to measure raw ISP baseline.
			DisableKeepAlives: true,
		},
	}

	channels, err := fetchTopLiveChannels(ctx, directCli)
	if err != nil || len(channels) == 0 {
		res.DirectErr = "не удалось получить список активных стримов"
		return res
	}

	var proxyUsherCli, proxyGQLCli *http.Client
	if strings.TrimSpace(localProxyAddr) != "" {
		res.ProxyTested = true
		pURL, _ := url.Parse("http://" + strings.TrimPrefix(localProxyAddr, "http://"))
		proxyUsherCli = &http.Client{
			Timeout: timeout + 3*time.Second,
			Transport: &http.Transport{
				Proxy:             http.ProxyURL(pURL),
				DisableKeepAlives: true,
			},
		}
		if config.NormalizeProfile(profile) == config.ProfileFull {
			proxyGQLCli = proxyUsherCli
		} else {
			proxyGQLCli = directCli
		}
	}

	// Scan up to 6 top channels to prefer one where ISP actually caps 1080p -> 720p,
	// falling back to the first working channel if none are capped.
	limit := 6
	if len(channels) < limit {
		limit = len(channels)
	}
	var fallback QualityProbeResult
	for i := 0; i < limit; i++ {
		ch := channels[i]
		cand := QualityProbeResult{Channel: ch}

		dTok, dSig, dGeo, dDur1, err := fetchPlaybackAccessToken(ctx, directCli, ch)
		if err != nil {
			cand.DirectErr = err.Error()
			if fallback.Channel == "" {
				fallback = cand
			}
			continue
		}
		dTop, dDur2, err := fetchTopManifestQuality(ctx, directCli, ch, dTok, dSig)
		if err != nil {
			cand.DirectErr = err.Error()
			if fallback.Channel == "" {
				fallback = cand
			}
			continue
		}
		cand.DirectTop = dTop
		cand.DirectGeoBlock = dGeo
		cand.DirectRTT = dDur1 + dDur2

		if res.ProxyTested {
			cand.ProxyTested = true
			pTok, pSig, pGeo, pDur1, err := fetchPlaybackAccessToken(ctx, proxyGQLCli, ch)
			if err != nil {
				cand.ProxyErr = err.Error()
			} else {
				pTop, pDur2, err := fetchTopManifestQuality(ctx, proxyUsherCli, ch, pTok, pSig)
				if err != nil {
					cand.ProxyErr = err.Error()
				} else {
					cand.ProxyTop = pTop
					cand.ProxyGeoBlock = pGeo
					cand.ProxyRTT = pDur1 + pDur2
					if !isFullHDOrHigher(dTop) && isFullHDOrHigher(pTop) {
						cand.Unlocked1080 = true
						return cand
					}
				}
			}
		}

		if fallback.Channel == "" || (fallback.DirectErr != "" && cand.DirectErr == "") {
			fallback = cand
		}
		if !res.ProxyTested {
			return cand
		}
	}

	if fallback.Channel != "" {
		return fallback
	}
	return res
}

func isFullHDOrHigher(top string) bool {
	return strings.Contains(top, "1920x1080") ||
		strings.Contains(top, "2560x1440") ||
		strings.Contains(top, "3840x2160") ||
		strings.Contains(top, "1080") ||
		strings.Contains(top, "1440")
}

func fetchTopLiveChannels(ctx context.Context, client *http.Client) ([]string, error) {
	q := `{"query":"query { streams(first: 15, options: {sort: VIEWER_COUNT}) { edges { node { broadcaster { login } } } } }"}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://gql.twitch.tv/gql", strings.NewReader(q))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Client-ID", twitchPublicClientID)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data struct {
			Streams struct {
				Edges []struct {
					Node struct {
						Broadcaster struct {
							Login string `json:"login"`
						} `json:"broadcaster"`
					} `json:"node"`
				} `json:"edges"`
			} `json:"streams"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	var out []string
	for _, e := range parsed.Data.Streams.Edges {
		if e.Node.Broadcaster.Login != "" {
			out = append(out, e.Node.Broadcaster.Login)
		}
	}
	return out, nil
}

func fetchPlaybackAccessToken(ctx context.Context, client *http.Client, channel string) (string, string, bool, time.Duration, error) {
	bodyMap := map[string]any{
		"operationName": "PlaybackAccessToken_Template",
		"query":         `query PlaybackAccessToken_Template($login: String!, $isLive: Boolean!, $playerType: String!, $platform: String!) { streamPlaybackAccessToken(channelName: $login, params: {platform: $platform, playerBackend: "mediaplayer", playerType: $playerType}) @include(if: $isLive) { value signature } }`,
		"variables": map[string]any{
			"isLive":     true,
			"login":      channel,
			"playerType": "site",
			"platform":   "web",
		},
	}
	b, _ := json.Marshal(bodyMap)
	t0 := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://gql.twitch.tv/gql", bytes.NewReader(b))
	if err != nil {
		return "", "", false, 0, err
	}
	req.Header.Set("Client-ID", twitchPublicClientID)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", false, time.Since(t0), err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	dur := time.Since(t0)
	if err != nil {
		return "", "", false, dur, err
	}
	var atr struct {
		Data struct {
			StreamPlaybackAccessToken *struct {
				Value     string `json:"value"`
				Signature string `json:"signature"`
			} `json:"streamPlaybackAccessToken"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &atr); err != nil || atr.Data.StreamPlaybackAccessToken == nil {
		return "", "", false, dur, fmt.Errorf("HTTP %d (токен недоступен)", resp.StatusCode)
	}
	val := atr.Data.StreamPlaybackAccessToken.Value
	sig := atr.Data.StreamPlaybackAccessToken.Signature
	geoBlocked := strings.Contains(val, "AUTHZ_GEO")
	return val, sig, geoBlocked, dur, nil
}

func fetchTopManifestQuality(ctx context.Context, client *http.Client, channel, token, sig string) (string, time.Duration, error) {
	q := url.Values{}
	q.Set("allow_source", "true")
	q.Set("allow_audio_only", "true")
	q.Set("fast_bread", "true")
	q.Set("player_backend", "mediaplayer")
	q.Set("playlist_include_framerate", "true")
	q.Set("reassignments_supported", "true")
	q.Set("sig", sig)
	q.Set("supported_codecs", "av1,h265,h264")
	q.Set("token", token)
	endpoint := fmt.Sprintf("https://usher.ttvnw.net/api/channel/hls/%s.m3u8?%s", url.PathEscape(channel), q.Encode())

	t0 := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", time.Since(t0), err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	dur := time.Since(t0)
	if err != nil {
		return "", dur, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", dur, fmt.Errorf("usher HTTP %d", resp.StatusCode)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			v, r := "", ""
			if m := reQualityVideo.FindStringSubmatch(line); len(m) > 1 {
				v = m[1]
			}
			if v == "audio_only" {
				continue
			}
			if m := reQualityRes.FindStringSubmatch(line); len(m) > 1 {
				r = m[1]
			}
			if v != "" && r != "" {
				return fmt.Sprintf("%s (%s)", v, r), dur, nil
			}
			if r != "" {
				return r, dur, nil
			}
		}
	}
	return "не определено", dur, nil
}
