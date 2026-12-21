//go:build linux

package e2e

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const diagnosticsAnimatedHTML = `<!doctype html>
<html>
<head><title>Diagnostics Stream</title></head>
<body style="margin:0;width:100vw;height:100vh;overflow:hidden;background:#1c64b0;color:#ffffff;font-family:monospace;">
<div id="box" style="position:fixed;left:16px;top:16px;width:96px;height:48px;background:#f0c020;"></div>
<script>
let n = 0;
setInterval(() => {
  n++;
  const box = document.getElementById('box');
  box.style.left = (16 + (n % 12) * 8) + 'px';
  box.style.background = (n % 2 === 0) ? '#f0c020' : '#20d080';
}, 80);
</script>
</body>
</html>`

var (
	diagHostRe  = regexp.MustCompile(`cap\s+([0-9]+(?:\.[0-9]+)?)ms\s+·\s+enc\s+([0-9]+(?:\.[0-9]+)?)ms\s+·\s+send\s+([0-9]+(?:\.[0-9]+)?)ms`)
	diagViewRe  = regexp.MustCompile(`dec\s+([0-9]+(?:\.[0-9]+)?)ms\s+·\s+ren\s+([0-9]+(?:\.[0-9]+)?)ms`)
	diagFPSRe   = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)\s+fps`)
	diagQueueRe = regexp.MustCompile(`([0-9]+)/([0-9]+)\s+·\s+drop\s+([0-9]+)`)
)

type parsedPipelineDiag struct {
	captureMs     float64
	encodeMs      float64
	sendMs        float64
	decodeMs      float64
	renderMs      float64
	fps           float64
	queueDepth    int
	queueCapacity int
	droppedFrames int
	codecCount    int
}

func startDiagnosticsTestSite(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(diagnosticsAnimatedHTML))
	}))
	t.Cleanup(srv.Close)
	return srv
}

type diagExpect struct {
	viewer        *PTYProcess
	offset        int
	expectedCodec string
}

func waitForPipelineDiagnostics(t *testing.T, exp diagExpect) parsedPipelineDiag {
	t.Helper()
	var parsed parsedPipelineDiag
	waitForCondition(t, 15*time.Second, func() error {
		out := exp.viewer.Output()
		if len(out) < exp.offset {
			return fmt.Errorf("output len %d < offset %d", len(out), exp.offset)
		}
		plain := stripDiagnosticsANSI(out[exp.offset:])
		got, err := parseRenderedPipelineDiag(plain, exp.expectedCodec)
		if err != nil {
			return err
		}
		parsed = got
		return nil
	})
	return parsed
}

func parseRenderedPipelineDiag(plain, expectedCodec string) (parsedPipelineDiag, error) {
	if !strings.Contains(plain, "Pipeline") {
		return parsedPipelineDiag{}, fmt.Errorf("missing Pipeline divider")
	}
	host, err := lastRegexMatch(diagHostRe, plain, "Host timing line")
	if err != nil {
		return parsedPipelineDiag{}, err
	}
	view, err := lastRegexMatch(diagViewRe, plain, "Viewer timing line")
	if err != nil {
		return parsedPipelineDiag{}, err
	}
	fpsMatch, err := lastRegexMatch(diagFPSRe, plain, "FPS value")
	if err != nil {
		return parsedPipelineDiag{}, err
	}
	queue, err := lastRegexMatch(diagQueueRe, plain, "Queue/drop stats")
	if err != nil {
		return parsedPipelineDiag{}, err
	}
	codecRe := regexp.MustCompile(regexp.QuoteMeta(expectedCodec) + `:([0-9]+)`)
	codec, err := lastRegexMatch(codecRe, plain, "codec counter "+expectedCodec+":N")
	if err != nil {
		return parsedPipelineDiag{}, err
	}

	parsed := parsedPipelineDiag{
		captureMs:     mustParseFloat(host[1]),
		encodeMs:      mustParseFloat(host[2]),
		sendMs:        mustParseFloat(host[3]),
		decodeMs:      mustParseFloat(view[1]),
		renderMs:      mustParseFloat(view[2]),
		fps:           mustParseFloat(fpsMatch[1]),
		queueDepth:    mustParseInt(queue[1]),
		queueCapacity: mustParseInt(queue[2]),
		droppedFrames: mustParseInt(queue[3]),
		codecCount:    mustParseInt(codec[1]),
	}
	return validatePositiveDiag(parsed)
}

func lastRegexMatch(re *regexp.Regexp, plain, label string) ([]string, error) {
	matches := re.FindAllStringSubmatch(plain, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("missing %s in modal", label)
	}
	return matches[len(matches)-1], nil
}

func validatePositiveDiag(parsed parsedPipelineDiag) (parsedPipelineDiag, error) {
	if parsed.captureMs <= 0 || parsed.encodeMs <= 0 || parsed.sendMs <= 0 {
		return parsedPipelineDiag{}, fmt.Errorf("host timings not all positive: %+v", parsed)
	}
	if parsed.decodeMs <= 0 || parsed.renderMs <= 0 || parsed.fps <= 0 {
		return parsedPipelineDiag{}, fmt.Errorf("viewer timings/fps not all positive: %+v", parsed)
	}
	if parsed.queueCapacity <= 0 || parsed.codecCount <= 0 {
		return parsedPipelineDiag{}, fmt.Errorf("queue capacity or codec count not positive: %+v", parsed)
	}
	return parsed, nil
}

func stripDiagnosticsANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) {
			if s[i+1] == '[' {
				i += 2
				for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
					i++
				}
				if i < len(s) {
					i++
				}
				continue
			}
			if s[i+1] == '_' {
				end := strings.Index(s[i+2:], "\x1b\\")
				if end >= 0 {
					i += 2 + end + 2
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func mustParseFloat(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func mustParseInt(s string) int {
	v, _ := strconv.Atoi(s)
	return v
}
