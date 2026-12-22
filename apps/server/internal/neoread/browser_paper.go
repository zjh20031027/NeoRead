package neoread

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"neoread.local/server/internal/scholar"
)

// Browser-assisted paper download. The Go server already resolves open-access
// sources on its own; many subscription publishers (Elsevier, Wiley, ACS,
// Science, IEEE, Optica, AIP, …) reject plain HTTP clients with bot challenges
// even on a campus network. This path loads the publisher page in the built-in
// headless Chromium, lets the challenge settle, and downloads the PDF with the
// resulting browser session. When a human verification cannot be automated it
// reports the challenge URL so the reader can finish it in the browser panel;
// the clearance cookie stays in the shared browser profile for the retry.

var (
	browserDOIRe       = regexp.MustCompile(`(?i)\b(10\.\d{4,9}/[-._;()/:A-Za-z0-9]+)`)
	browserArxivRe     = regexp.MustCompile(`(?i)^(?:arxiv:\s*)?(\d{4}\.\d{4,5}(?:v\d+)?|[a-z-]+(?:\.[A-Z]{2})?/\d{7})$`)
	browserDoiPrefixRe = regexp.MustCompile(`(?i)^doi:\s*`)
	browserDoiPathRe   = regexp.MustCompile(`(?i)(?:doi\.org/|doi/pdf/|doi/pdfdirect/|article/|abs/)(10\.\d{4,9}/[^\s?#]+)`)
	browserChallengeRe = regexp.MustCompile(`(?i)just a moment|attention required|checking your browser|verify(?:ing)? (?:that )?you are (?:a )?human|performing security verification|security verification|enable javascript and cookies|ddos-guard|one more step|security check|complete the security check|access denied|request blocked|radware|press (?:&|and) hold|请稍候|安全验证|正在进行安全验证|人机验证|验证您是人类|captcha|enter the letters|验证码`)
	browserCaptchaRe   = regexp.MustCompile(`(?i)captcha|enter the letters|验证码`)
	browserTitleSplit  = regexp.MustCompile(`[^\p{L}\p{N}]+`)
	browserIEEEDocRe   = regexp.MustCompile(`(?i)ieeexplore\.ieee\.org/(?:abstract/)?document/(\d{5,})`)
	browserIEEEArnRe   = regexp.MustCompile(`(?i)[?&]arnumber=(\d{5,})`)
	browserDispStarRe  = regexp.MustCompile(`(?i)filename\*=UTF-8''([^;]+)`)
	browserDispNameRe  = regexp.MustCompile(`(?i)filename="?([^";]+)"?`)
	browserUnsafeName  = regexp.MustCompile(`[\\/:*?"<>|\x00-\x1f]+`)
	browserNonSlug     = regexp.MustCompile(`[^\p{L}\p{N}._-]+`)
)

const browserProbeScript = `(() => {
  const abs = (u) => { try { return new URL(u, location.href).href; } catch { return ""; } };
  const urls = [];
  const add = (u, kind) => {
    if (!u || /["'\\<>\s]/.test(u)) return;
    const full = abs(u);
    if (!full || !/^https?:/i.test(full) || /%22|%27|%5c/i.test(full)) return;
    urls.push({ url: full, kind });
  };
  document.querySelectorAll('meta[name="citation_pdf_url"],meta[name="eprints.document_url"],meta[name="bepress_citation_pdf_url"],meta[name="wkhealth_pdf_url"]').forEach((m) => add(m.getAttribute("content") || "", "meta"));
  document.querySelectorAll('link[type="application/pdf"]').forEach((l) => add(l.getAttribute("href") || "", "link"));
  document.querySelectorAll('a[href],iframe[src],embed[src],object[data]').forEach((el) => {
    const raw = el.getAttribute("href") || el.getAttribute("src") || el.getAttribute("data") || "";
    const low = raw.toLowerCase();
    if (/\.pdf(?:$|[?#])|pdfdirect|pdfft|pdfdownload|downloadpdf|article-pdf|\/pdf\/|stamp\.jsp|stamppdf|getpdf|viewmedia|fulltext.*pdf/.test(low)) add(raw, "el");
  });
  const html = document.documentElement ? document.documentElement.innerHTML : "";
  const scan = (re) => {
    let m; let n = 0;
    while ((m = re.exec(html)) && n < 20) {
      n++;
      const cleaned = m[0].replace(/\\\//g, "/").replace(/\\u0026/g, "&").replace(/&amp;/g, "&");
      const low = cleaned.toLowerCase();
      if (/\.pdf(?:$|[?#"])|pdfdirect|pdfft|stamp|download|viewmedia/.test(low)) add(cleaned, "script");
    }
  };
  scan(/https?:\\?\/\\?\/[^"'\\\s<>]+/gi);
  scan(/["'](\/[^"']*(?:pdf|pdfft|stamp|viewmedia)[^"']*)["']/gi);
  return {
    href: location.href,
    title: document.title || "",
    ready: document.readyState,
    text: (document.body ? document.body.innerText : "").slice(0, 1200),
    urls: urls.slice(0, 80)
  };
})()`

// fetchPDFScript downloads a URL from inside the browser page (so it uses the
// browser's cookies, TLS stack and client hints) and returns base64 bytes.
const fetchPDFScript = `(async (u) => {
  try {
    const res = await fetch(u, {credentials: "include", cache: "no-store", headers: {"Accept": "application/pdf,application/octet-stream;q=0.9,text/html;q=0.5,*/*;q=0.8"}});
    if (!res.ok) return {status: res.status};
    const buf = new Uint8Array(await res.arrayBuffer());
    if (buf.length < 8 || buf[0] !== 0x25 || buf[1] !== 0x50 || buf[2] !== 0x44 || buf[3] !== 0x46) return {status: res.status, len: buf.length, type: res.headers.get("content-type") || ""};
    let out = "";
    const chunk = 0x8000;
    for (let i = 0; i < buf.length; i += chunk) out += String.fromCharCode.apply(null, buf.subarray(i, i + chunk));
    return {status: res.status, data: btoa(out), len: buf.length};
  } catch (e) { return {error: String((e && e.message) || e)}; }
})`

type browserTarget struct {
	DOI     string
	Title   string
	Landing string
}

type browserProbe struct {
	Href  string `json:"href"`
	Title string `json:"title"`
	Ready string `json:"ready"`
	Text  string `json:"text"`
	URLs  []struct {
		URL  string `json:"url"`
		Kind string `json:"kind"`
	} `json:"urls"`
}

type browserChallengeError struct {
	URL     string
	Title   string
	Message string
}

func (e *browserChallengeError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "出版商页面要求人机验证，自动下载没有通过"
}

type browserPaperResult struct {
	Bytes    []byte
	Filename string
	DOI      string
	Title    string
	Source   string
}

func isPDFBytes(data []byte) bool {
	return len(data) > 5 && data[0] == 0x25 && data[1] == 0x50 && data[2] == 0x44 && data[3] == 0x46 && data[4] == 0x2d
}

func normalizeDOI(value string) string {
	doi := strings.TrimSpace(value)
	doi = browserDoiPrefixRe.ReplaceAllString(doi, "")
	if decoded, err := url.QueryUnescape(doi); err == nil {
		doi = decoded
	}
	m := browserDOIRe.FindStringSubmatch(doi)
	if m == nil {
		return ""
	}
	return strings.TrimRight(m[1], ".,;)]")
}

var titleStopWords = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "for": true, "and": true, "or": true, "in": true, "on": true, "with": true, "to": true,
	"from": true, "by": true, "using": true, "via": true, "at": true, "as": true, "is": true, "are": true, "be": true, "into": true,
	"based": true, "toward": true, "towards": true, "under": true, "over": true, "between": true, "through": true,
}

func titleWords(text string) map[string]bool {
	words := map[string]bool{}
	for _, w := range strings.Fields(browserTitleSplit.ReplaceAllString(strings.ToLower(text), " ")) {
		if w == "" || titleStopWords[w] {
			continue
		}
		runes := []rune(w)
		isCJK := runes[0] >= 0x4e00 && runes[0] <= 0x9fff
		if len(runes) > 1 || isCJK {
			words[w] = true
		}
	}
	return words
}

func titleSimilarity(a, b string) float64 {
	x, y := titleWords(a), titleWords(b)
	if len(x) == 0 || len(y) == 0 {
		return 0
	}
	both := 0
	for w := range x {
		if y[w] {
			both++
		}
	}
	return float64(both) / float64(len(x)+len(y)-both)
}

func safePaperName(target browserTarget, filename string) string {
	if filename != "" && strings.HasSuffix(strings.ToLower(filename), ".pdf") {
		cleaned := strings.TrimSpace(browserUnsafeName.ReplaceAllString(filename, "_"))
		if cleaned != "" {
			if strings.HasSuffix(strings.ToLower(cleaned), ".pdf") {
				return cleaned
			}
			return cleaned + ".pdf"
		}
	}
	stem := ""
	if target.DOI != "" {
		stem = browserNonSlug.ReplaceAllString(target.DOI, "_")
		stem = strings.NewReplacer("/", "_").Replace(stem)
	}
	if stem == "" {
		title := target.Title
		if title == "" {
			title = "paper"
		}
		stem = strings.Trim(browserNonSlug.ReplaceAllString(title, "_"), "_")
		runes := []rune(stem)
		if len(runes) > 80 {
			stem = string(runes[:80])
		}
		if stem == "" {
			stem = "paper"
		}
	}
	if !strings.HasSuffix(strings.ToLower(stem), ".pdf") {
		stem += ".pdf"
	}
	return stem
}

func directPdfURLs(doi string) []string {
	d := strings.ToLower(doi)
	var out []string
	push := func(u string) {
		for _, existing := range out {
			if existing == u {
				return
			}
		}
		out = append(out, u)
	}
	if strings.HasPrefix(d, "10.1038/") {
		push("https://www.nature.com/articles/" + doi[len("10.1038/"):] + ".pdf")
	}
	for _, prefix := range []string{"10.1007/", "10.1038/", "10.1186/", "10.1057/", "10.3758/", "10.1140/"} {
		if strings.HasPrefix(d, prefix) {
			push("https://link.springer.com/content/pdf/" + doi + ".pdf")
			break
		}
	}
	if strings.HasPrefix(d, "10.1002/") || strings.HasPrefix(d, "10.1111/") {
		push("https://onlinelibrary.wiley.com/doi/pdfdirect/" + doi + "?download=true")
	}
	if strings.HasPrefix(d, "10.1021/") {
		push("https://pubs.acs.org/doi/pdf/" + doi + "?download=true")
	}
	if strings.HasPrefix(d, "10.1126/") {
		push("https://www.science.org/doi/pdf/" + doi + "?download=true")
	}
	if strings.HasPrefix(d, "10.1088/") {
		push("https://iopscience.iop.org/article/" + doi + "/pdf")
	}
	if strings.HasPrefix(d, "10.1093/") {
		push("https://academic.oup.com/doi/pdf/" + doi)
	}
	if strings.HasPrefix(d, "10.1017/") {
		push("https://www.cambridge.org/core/services/aop-cambridge-core/content/view/pdf/" + doi)
	}
	return out
}

func ieeePdfURL(pageURL string) string {
	arnumber := ""
	if m := browserIEEEDocRe.FindStringSubmatch(pageURL); m != nil {
		arnumber = m[1]
	} else if m := browserIEEEArnRe.FindStringSubmatch(pageURL); m != nil {
		arnumber = m[1]
	}
	if arnumber == "" {
		return ""
	}
	return "https://ieeexplore.ieee.org/stampPDF/getPDF.jsp?tp=&arnumber=" + arnumber + "&ref="
}

func isSupplementaryURL(u string) bool {
	low := strings.ToLower(u)
	for _, marker := range []string{"suppl", "supplement", "supporting-info", "supporting_info", "supportinginfo", "-sm.pdf", "_sm.pdf"} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

func browserRank(kind string) int {
	switch kind {
	case "meta":
		return 0
	case "link":
		return 1
	case "el":
		return 2
	default:
		return 3
	}
}

func candidateScore(u, kind string) int {
	low := strings.ToLower(u)
	score := 60
	switch browserRank(kind) {
	case 0:
		score = 100
	case 1:
		score = 80
	}
	if regexp.MustCompile(`\.pdf(?:$|[?#])`).MatchString(low) {
		score += 10
	}
	if regexp.MustCompile(`article-pdf|pdfdirect|/pdf/|stampdf|getpdf|viewmedia|pdfft`).MatchString(low) {
		score += 20
	}
	if strings.Contains(low, "stamp.jsp") {
		score -= 20
	}
	if strings.Contains(low, "%22") || strings.Contains(low, "%5c") {
		score -= 300
	}
	if isSupplementaryURL(low) {
		score -= 250
	}
	return score
}

// ---------- metadata lookups (direct, never through a proxy) ----------

func browserHTTPClient(timeout time.Duration) *http.Client {
	transport := &http.Transport{Proxy: nil, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 30 * time.Second}
	return &http.Client{Timeout: timeout, Transport: transport}
}

// ---------- Node-assisted direct download ----------
//
// Some publishers (APS behind Cloudflare, for example) hand out a JS
// challenge to Go's TLS stack and to headless Chromium, while Node's fetch
// (undici) gets the normal page and PDF on the very same campus egress IP.
// The helper below asks Node to retrieve a URL; the Go side parses the
// landing page and retries candidate PDF links. It removes the need for the
// browser and for manual verification in those cases. Any failure silently
// falls back to the existing browser flow.

const nodeFetchScript = `const fs = require("fs");
const [url, referer, dest, maxRaw, ua] = process.argv.slice(1);
const maxBytes = Number(maxRaw) || 0;
(async () => {
  const headers = {
    "user-agent": ua,
    "accept": "application/pdf,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8",
    "accept-language": "en-US,en;q=0.9,zh-CN;q=0.8,zh;q=0.7",
    "sec-fetch-dest": "document",
    "sec-fetch-mode": "navigate",
    "sec-fetch-site": referer ? "same-origin" : "none",
    "upgrade-insecure-requests": "1"
  };
  if (referer) headers.referer = referer;
  try {
    const res = await fetch(url, { redirect: "follow", headers, signal: AbortSignal.timeout(70000) });
    const type = res.headers.get("content-type") || "";
    const length = Number(res.headers.get("content-length") || 0);
    if (maxBytes > 0 && length > maxBytes) {
      console.log(JSON.stringify({ status: res.status, type, url: res.url, len: length, tooLarge: true }));
      return;
    }
    const buf = Buffer.from(await res.arrayBuffer());
    if (maxBytes > 0 && buf.length > maxBytes) {
      console.log(JSON.stringify({ status: res.status, type, url: res.url, len: buf.length, tooLarge: true }));
      return;
    }
    fs.writeFileSync(dest, buf);
    console.log(JSON.stringify({ status: res.status, type, url: res.url, len: buf.length, disposition: res.headers.get("content-disposition") || "" }));
  } catch (e) {
    console.log(JSON.stringify({ error: String((e && e.message) || e), cause: String((e && e.cause && (e.cause.code || e.cause.message)) || ""), url }));
    process.exitCode = 1;
  }
})();
`

type nodeFetchResult struct {
	Status      int    `json:"status"`
	Type        string `json:"type"`
	URL         string `json:"url"`
	Len         int64  `json:"len"`
	Disposition string `json:"disposition"`
	TooLarge    bool   `json:"tooLarge"`
	Error       string `json:"error"`
	Cause       string `json:"cause"`
}

var (
	nodeMetaTagRe   = regexp.MustCompile(`(?is)<meta\b[^>]*>`)
	nodeHTMLAttrRe  = regexp.MustCompile(`(?is)([a-z0-9_:-]+)\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	nodeHrefRe      = regexp.MustCompile(`(?is)(?:href|src|data)\s*=\s*(?:"([^"]+)"|'([^']+)')`)
	nodeAPSLandRe   = regexp.MustCompile(`(?i)^https?://journals\.aps\.org/([a-z0-9-]+)/(?:abstract|pdf)/(10\.\d{4,9}/[^?#]+)`)
	nodePDFHrefRe   = regexp.MustCompile(`(?i)\.pdf(?:$|[?#])|pdfdirect|article-pdf|stamppdf|getpdf|viewmedia|pdfft`)
	nodeHTMLPDFMeta = map[string]bool{
		"citation_pdf_url":         true,
		"eprints.document_url":     true,
		"bepress_citation_pdf_url": true,
		"wkhealth_pdf_url":         true,
	}
)

func nodeExecutable() string {
	if value := strings.TrimSpace(os.Getenv("NEOREAD_NODE")); value != "" {
		return value
	}
	return "node"
}

func fetchURLWithNode(ctx context.Context, rawURL, referer, userAgent, dest string, maxBytes int64, timeout time.Duration) (nodeFetchResult, error) {
	var out nodeFetchResult
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, nodeExecutable(), "-e", nodeFetchScript, rawURL, referer, dest, strconv.FormatInt(maxBytes, 10), userAgent)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	line := ""
	for _, part := range strings.Split(stdout.String(), "\n") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			line = trimmed
		}
	}
	if line == "" {
		if runErr != nil {
			return out, fmt.Errorf("node fetch: %v: %s", runErr, strings.TrimSpace(stderr.String()))
		}
		return out, errors.New("node fetch: empty response")
	}
	if err := json.Unmarshal([]byte(line), &out); err != nil {
		return out, fmt.Errorf("node fetch: %v", err)
	}
	if out.Error != "" {
		if out.Cause != "" {
			return out, fmt.Errorf("%s (%s)", out.Error, out.Cause)
		}
		return out, errors.New(out.Error)
	}
	if runErr != nil {
		return out, runErr
	}
	if cctx.Err() != nil {
		return out, cctx.Err()
	}
	return out, nil
}

func resolveHTTPReference(raw, base string) string {
	raw = strings.TrimSpace(stdhtml.UnescapeString(raw))
	if raw == "" || strings.HasPrefix(raw, "#") {
		return ""
	}
	ref, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if base != "" {
		if b, err := url.Parse(base); err == nil {
			ref = b.ResolveReference(ref)
		}
	}
	if ref.Scheme != "http" && ref.Scheme != "https" {
		return ""
	}
	out := ref.String()
	if strings.ContainsAny(out, "\r\n\t \"'<>\\") {
		return ""
	}
	return out
}

func apsPDFURLFromLanding(raw string) string {
	m := nodeAPSLandRe.FindStringSubmatch(raw)
	if m == nil {
		return ""
	}
	return "https://journals.aps.org/" + strings.ToLower(m[1]) + "/pdf/" + strings.TrimRight(m[2], "/")
}

// pdfLinksFromHTML extracts PDF targets from a publisher landing page, with
// APS's abstract→pdf URL conversion first (APS's citation_pdf_url points at a
// redirect that lands back on the abstract HTML page instead of the PDF).
func pdfLinksFromHTML(data []byte, base string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(raw string) {
		u := resolveHTTPReference(raw, base)
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		out = append(out, u)
	}
	if aps := apsPDFURLFromLanding(base); aps != "" {
		add(aps)
	}
	for _, tag := range nodeMetaTagRe.FindAll(data, 80) {
		attrs := map[string]string{}
		for _, m := range nodeHTMLAttrRe.FindAllSubmatch(tag, -1) {
			key := strings.ToLower(string(m[1]))
			value := string(m[2])
			if value == "" {
				value = string(m[3])
			}
			attrs[key] = stdhtml.UnescapeString(value)
		}
		name := strings.ToLower(attrs["name"])
		if !nodeHTMLPDFMeta[name] {
			name = strings.ToLower(attrs["property"])
		}
		if nodeHTMLPDFMeta[name] && attrs["content"] != "" {
			add(attrs["content"])
		}
	}
	anchors := 0
	for _, m := range nodeHrefRe.FindAllSubmatch(data, -1) {
		raw := string(m[1])
		if raw == "" {
			raw = string(m[2])
		}
		raw = stdhtml.UnescapeString(raw)
		if !nodePDFHrefRe.MatchString(raw) {
			continue
		}
		if aps := apsPDFURLFromLanding(raw); aps != "" {
			add(aps)
		} else {
			add(raw)
		}
		anchors++
		if anchors >= 12 {
			break
		}
	}
	return out
}

func filenameFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	base := u.Path
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if !strings.HasSuffix(strings.ToLower(base), ".pdf") {
		return ""
	}
	if decoded, err := url.PathUnescape(base); err == nil {
		return decoded
	}
	return base
}

func (s *Server) downloadPaperDirectWithNode(ctx context.Context, target browserTarget, userAgent string, deadline time.Time) (*browserPaperResult, bool) {
	phaseUntil := time.Now().Add(70 * time.Second)
	if deadline.Before(phaseUntil) {
		phaseUntil = deadline
	}
	tmp, err := os.CreateTemp("", "neoread-nodefetch-*")
	if err != nil {
		return nil, false
	}
	path := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(path)

	doi := target.DOI
	landing := strings.TrimSpace(target.Landing)
	if landing == "" && doi != "" {
		landing = "https://doi.org/" + doi
	}
	seen := map[string]bool{}
	var candidates []string
	addCandidate := func(raw string) {
		if raw == "" || seen[raw] {
			return
		}
		seen[raw] = true
		candidates = append(candidates, raw)
	}
	referer := landing
	finish := func(data []byte, res nodeFetchResult, fallbackURL string) *browserPaperResult {
		filename := filenameFromDisposition(res.Disposition)
		if filename == "" {
			filename = filenameFromURL(res.URL)
		}
		if filename == "" {
			filename = filenameFromURL(fallbackURL)
		}
		source := res.URL
		if source == "" {
			source = fallbackURL
		}
		return &browserPaperResult{
			Bytes:    data,
			Filename: safePaperName(target, filename),
			DOI:      doi,
			Title:    target.Title,
			Source:   source,
		}
	}

	// Load the landing page first: it yields the publisher's own PDF link
	// (citation_pdf_url, APS abstract→pdf, …) and may already be a PDF.
	if landing != "" && time.Now().Before(phaseUntil) {
		if res, err := fetchURLWithNode(ctx, landing, "", userAgent, path, 2<<20, 22*time.Second); err == nil && res.Status >= 200 && res.Status < 400 && !res.TooLarge {
			if res.URL != "" {
				referer = res.URL
			}
			if data, readErr := os.ReadFile(path); readErr == nil {
				if isPDFBytes(data) {
					return finish(data, res, landing), true
				}
				base := res.URL
				if base == "" {
					base = landing
				}
				for _, link := range pdfLinksFromHTML(data, base) {
					addCandidate(link)
				}
				if doi == "" {
					if extracted := normalizeDOI(base); extracted != "" {
						doi = extracted
						target.DOI = extracted
					}
				}
			}
		}
	}
	if doi != "" {
		for _, guess := range directPdfURLs(doi) {
			addCandidate(guess)
		}
	}
	if regexp.MustCompile(`(?i)\.pdf(?:$|[?#])`).MatchString(landing) {
		addCandidate(landing)
	}

	attempts := 0
	for _, candidate := range candidates {
		if attempts >= 6 || !time.Now().Before(phaseUntil) || ctx.Err() != nil {
			break
		}
		attempts++
		ref := ""
		if referer != "" && sameOrigin(candidate, referer) {
			ref = referer
		}
		remaining := time.Until(phaseUntil)
		if remaining > 50*time.Second {
			remaining = 50 * time.Second
		}
		res, err := fetchURLWithNode(ctx, candidate, ref, userAgent, path, int64(maxImportBytes), remaining)
		if err != nil || res.TooLarge || res.Status < 200 || res.Status >= 300 {
			continue
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil || !isPDFBytes(data) {
			continue
		}
		return finish(data, res, candidate), true
	}
	return nil, false
}

func crossrefTitleSearch(ctx context.Context, title string) (browserTarget, bool) {
	client := browserHTTPClient(22 * time.Second)
	u := "https://api.crossref.org/works?rows=5&select=DOI,title,URL,resource,link&query.bibliographic=" + url.QueryEscape(title)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return browserTarget{}, false
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", chromeUserAgent("")+" mailto:neoread@example.com")
	resp, err := client.Do(req)
	if err != nil {
		return browserTarget{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return browserTarget{}, false
	}
	var body struct {
		Message struct {
			Items []struct {
				DOI      string   `json:"DOI"`
				Title    []string `json:"title"`
				URL      string   `json:"URL"`
				Resource struct {
					Primary struct {
						URL string `json:"URL"`
					} `json:"primary"`
				} `json:"resource"`
			} `json:"items"`
		} `json:"message"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body) != nil {
		return browserTarget{}, false
	}
	best := browserTarget{}
	bestScore := 0.55
	for _, item := range body.Message.Items {
		candidateTitle := ""
		if len(item.Title) > 0 {
			candidateTitle = item.Title[0]
		}
		score := titleSimilarity(title, candidateTitle)
		if score < bestScore {
			continue
		}
		doi := normalizeDOI(item.DOI)
		if doi == "" {
			continue
		}
		bestScore = score
		landing := item.Resource.Primary.URL
		if landing == "" {
			landing = item.URL
		}
		if landing == "" {
			landing = "https://doi.org/" + doi
		}
		best = browserTarget{DOI: doi, Title: candidateTitle, Landing: landing}
	}
	return best, best.DOI != ""
}

func semanticScholarTitleSearch(ctx context.Context, title string) (browserTarget, bool) {
	client := browserHTTPClient(22 * time.Second)
	u := "https://api.semanticscholar.org/graph/v1/paper/search/match?fields=title,externalIds,openAccessPdf,url&query=" + url.QueryEscape(title)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return browserTarget{}, false
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return browserTarget{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return browserTarget{}, false
	}
	var body struct {
		Data []struct {
			Title       string `json:"title"`
			ExternalIDs struct {
				DOI   string `json:"DOI"`
				ArXiv string `json:"ArXiv"`
			} `json:"externalIds"`
			URL string `json:"url"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body) != nil || len(body.Data) == 0 {
		return browserTarget{}, false
	}
	item := body.Data[0]
	if item.Title == "" || titleSimilarity(title, item.Title) < 0.5 {
		return browserTarget{}, false
	}
	doi := normalizeDOI(item.ExternalIDs.DOI)
	if doi == "" {
		return browserTarget{}, false
	}
	return browserTarget{DOI: doi, Title: item.Title, Landing: "https://doi.org/" + doi}, true
}

func resolveBrowserTarget(ctx context.Context, ref string) (browserTarget, error) {
	trimmed := strings.TrimSpace(ref)
	stripped := browserDoiPrefixRe.ReplaceAllString(trimmed, "")
	low := strings.ToLower(stripped)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		u, err := url.Parse(stripped)
		if err != nil {
			return browserTarget{}, errors.New("论文链接无效")
		}
		host := strings.ToLower(u.Hostname())
		if host == "doi.org" || host == "dx.doi.org" {
			if doi := normalizeDOI(strings.TrimPrefix(u.Path, "/")); doi != "" {
				return browserTarget{DOI: doi, Landing: "https://doi.org/" + doi}, nil
			}
		}
		if m := browserDoiPathRe.FindStringSubmatch(stripped); m != nil {
			return browserTarget{Landing: stripped, DOI: normalizeDOI(m[1])}, nil
		}
		return browserTarget{Landing: stripped}, nil
	}
	if strings.HasPrefix(stripped, "10.") {
		if doi := normalizeDOI(stripped); doi != "" {
			return browserTarget{DOI: doi, Landing: "https://doi.org/" + doi}, nil
		}
	}
	if browserArxivRe.MatchString(trimmed) {
		return browserTarget{}, errors.New("arXiv 论文可直接由服务端下载，无需浏览器协助")
	}
	if utf8.RuneCountInString(trimmed) < 6 {
		return browserTarget{}, errors.New("无法识别论文标识，请填写 DOI、链接或完整标题")
	}
	if t, ok := crossrefTitleSearch(ctx, trimmed); ok {
		return t, nil
	}
	if t, ok := semanticScholarTitleSearch(ctx, trimmed); ok {
		return t, nil
	}
	return browserTarget{}, errors.New("没有找到这篇论文，请检查标题、DOI 或链接")
}

// ---------- page helpers ----------

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func probeLabel(p browserProbe) string {
	text := []rune(p.Text)
	if len(text) > 600 {
		text = text[:600]
	}
	return p.Title + "\n" + string(text)
}

func probePage(ctx context.Context, page *cdpPage) (browserProbe, error) {
	var probe browserProbe
	err := page.Evaluate(ctx, browserProbeScript, false, &probe)
	return probe, err
}

func fetchPDFInPage(ctx context.Context, page *cdpPage, target string, useLocation bool) ([]byte, error) {
	var arg string
	if useLocation {
		arg = "location.href"
	} else {
		raw, _ := json.Marshal(target)
		arg = string(raw)
	}
	expr := "(" + fetchPDFScript + ")(" + arg + ")"
	var result struct {
		Status int    `json:"status"`
		Data   string `json:"data"`
		Len    int    `json:"len"`
		Type   string `json:"type"`
		Error  string `json:"error"`
	}
	if err := page.Evaluate(ctx, expr, true, &result); err != nil {
		return nil, err
	}
	if result.Error != "" {
		return nil, errors.New(result.Error)
	}
	if result.Data == "" {
		return nil, fmt.Errorf("不是 PDF（status=%d len=%d type=%s）", result.Status, result.Len, result.Type)
	}
	bytes, err := base64.StdEncoding.DecodeString(result.Data)
	if err != nil {
		return nil, err
	}
	if !isPDFBytes(bytes) {
		return nil, errors.New("下载内容不是有效 PDF")
	}
	return bytes, nil
}

func cookieHeaderFor(cookies []cdpCookie, u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	now := float64(time.Now().Unix())
	var parts []string
	for _, c := range cookies {
		if !c.Session && c.Expires > 0 && c.Expires < now {
			continue
		}
		if c.Secure && u.Scheme != "https" {
			continue
		}
		domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		if domain != "" {
			if c.Domain[0] == '.' {
				if host != domain && !strings.HasSuffix(host, "."+domain) {
					continue
				}
			} else if host != domain {
				continue
			}
		}
		cpath := c.Path
		if cpath == "" {
			cpath = "/"
		}
		if !strings.HasPrefix(path, cpath) {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

func filenameFromDisposition(value string) string {
	if m := browserDispStarRe.FindStringSubmatch(value); m != nil {
		if decoded, err := url.QueryUnescape(strings.TrimSpace(m[1])); err == nil {
			return decoded
		}
		return strings.TrimSpace(m[1])
	}
	if m := browserDispNameRe.FindStringSubmatch(value); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// fetchPDFWithCookies repeats the request with Go's HTTP client using the
// browser's cookies. It covers PDFs whose bytes a page cannot fetch itself
// (cross-origin without CORS, or attachment responses).
func fetchPDFWithCookies(ctx context.Context, page *cdpPage, userAgent, target, referer string) ([]byte, string, error) {
	cookies, err := page.Cookies(ctx)
	if err != nil {
		return nil, "", err
	}
	client := browserHTTPClient(60 * time.Second)
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 8 {
			return errors.New("重定向次数过多")
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Accept", "application/pdf,application/octet-stream;q=0.9,text/html;q=0.5,*/*;q=0.8")
		req.Header.Set("Accept-Language", "en-US,en;q=0.9,zh-CN;q=0.8,zh;q=0.7")
		if cookie := cookieHeaderFor(cookies, req.URL); cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/pdf,application/octet-stream;q=0.9,text/html;q=0.5,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9,zh-CN;q=0.8,zh;q=0.7")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if cookie := cookieHeaderFor(cookies, req.URL); cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	limit := int64(maxImportBytes) + 1
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > int64(maxImportBytes) {
		return nil, "", errors.New("PDF 超过大小限制")
	}
	if !isPDFBytes(data) {
		return nil, "", fmt.Errorf("不是 PDF（content-type=%s）", resp.Header.Get("Content-Type"))
	}
	filename := ""
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		filename = filenameFromDisposition(cd)
	}
	if filename == "" && resp.Header.Get("Content-Type") != "" {
		if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err == nil {
			filename = params["name"]
		}
	}
	return data, filename, nil
}

func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// ---------- landing page loading ----------

// loadLandingPage navigates to the landing page and waits for it to settle or
// expose PDF links. Human verification that cannot clear itself is reported as
// a challenge so the reader can finish it in the browser panel.
func loadLandingPage(ctx context.Context, page *cdpPage, target string, deadline time.Time, challengeBudget time.Duration) (browserProbe, error) {
	started := time.Now()
	_ = page.Navigate(ctx, target, "")
	challengeUntil := started.Add(challengeBudget)
	if challengeUntil.After(deadline) {
		challengeUntil = deadline
	}
	var last browserProbe
	var quietSince, challengeSince time.Time
	for time.Now().Before(challengeUntil) {
		if !sleepCtx(ctx, 600*time.Millisecond) {
			return last, ctx.Err()
		}
		probe, err := probePage(ctx, page)
		if err != nil {
			continue
		}
		last = probe
		if probe.Ready != "complete" {
			quietSince = time.Time{}
			continue
		}
		label := probeLabel(probe)
		if browserChallengeRe.MatchString(label) {
			quietSince = time.Time{}
			if challengeSince.IsZero() {
				challengeSince = time.Now()
			}
			if browserCaptchaRe.MatchString(label) || time.Since(challengeSince) > 20*time.Second {
				return probe, &browserChallengeError{
					URL:     probe.Href,
					Title:   probe.Title,
					Message: "出版商页面要求人机验证，自动下载没有通过。请在 NeoRead 的内置浏览器中打开出版社页面完成验证，然后回来重试导入。",
				}
			}
			continue
		}
		challengeSince = time.Time{}
		if len(probe.URLs) > 0 {
			return probe, nil
		}
		// Chromium's built-in PDF viewer (or a blank document) has no title,
		// text or links; the caller can fetch that final URL directly.
		if strings.TrimSpace(probe.Title) == "" && strings.TrimSpace(probe.Text) == "" && probe.Href != "" && probe.Href != "about:blank" {
			if quietSince.IsZero() {
				quietSince = time.Now()
			}
			if time.Since(quietSince) > 1200*time.Millisecond {
				return probe, nil
			}
			continue
		}
		if quietSince.IsZero() {
			quietSince = time.Now()
		}
		// Let client-side redirects and injected meta tags settle.
		if time.Since(quietSince) > 2500*time.Millisecond {
			return probe, nil
		}
	}
	return last, nil
}

// fetchViaNavigation opens a candidate URL in the page and captures the PDF
// that the publisher redirects to (signed/watermarked links, cookies set on
// the way).
func fetchViaNavigation(ctx context.Context, page *cdpPage, userAgent, target, referer string, budget time.Duration) ([]byte, *browserChallengeError) {
	_ = page.Navigate(ctx, target, referer)
	until := time.Now().Add(budget)
	var quietSince, challengeSince time.Time
	var seenHref string
	for time.Now().Before(until) {
		if !sleepCtx(ctx, 600*time.Millisecond) {
			return nil, nil
		}
		cur, err := page.Location(ctx)
		if err != nil || cur == "" || cur == "about:blank" {
			continue
		}
		probe, probeErr := probePage(ctx, page)
		if probeErr == nil && probe.Href != "" {
			cur = probe.Href
		}
		label := probeLabel(probe)
		if browserChallengeRe.MatchString(label) {
			if challengeSince.IsZero() {
				challengeSince = time.Now()
			}
			if browserCaptchaRe.MatchString(label) || time.Since(challengeSince) > 20*time.Second {
				return nil, &browserChallengeError{
					URL:     cur,
					Title:   probe.Title,
					Message: "出版商页面要求人机验证，自动下载没有通过。请在 NeoRead 的内置浏览器中打开出版社页面完成验证，然后回来重试导入。",
				}
			}
			continue
		}
		challengeSince = time.Time{}
		if probe.Ready != "complete" {
			continue
		}
		pdfViewer := strings.TrimSpace(probe.Title) == "" && strings.TrimSpace(probe.Text) == "" && len(probe.URLs) == 0
		if pdfViewer {
			if quietSince.IsZero() {
				quietSince = time.Now()
			}
			if time.Since(quietSince) > 900*time.Millisecond {
				if data, err := fetchPDFInPage(ctx, page, "", true); err == nil && len(data) > 0 {
					return data, nil
				}
				if data, _, err := fetchPDFWithCookies(ctx, page, userAgent, cur, referer); err == nil && len(data) > 0 {
					return data, nil
				}
				quietSince = time.Now()
			}
			continue
		}
		if seenHref != cur {
			seenHref = cur
			quietSince = time.Time{}
			if data, err := fetchPDFInPage(ctx, page, cur, false); err == nil && len(data) > 0 {
				return data, nil
			}
			if data, _, err := fetchPDFWithCookies(ctx, page, userAgent, cur, referer); err == nil && len(data) > 0 {
				return data, nil
			}
			continue
		}
		if quietSince.IsZero() {
			quietSince = time.Now()
		}
		if time.Since(quietSince) > 1800*time.Millisecond {
			return nil, nil
		}
	}
	return nil, nil
}

// ---------- main download flow ----------

func (s *Server) downloadPaperWithBrowser(ctx context.Context, rawRef string) (*browserPaperResult, error) {
	ref := strings.TrimSpace(rawRef)
	if ref == "" {
		return nil, errors.New("请填写 DOI、论文链接或标题")
	}
	bm := s.browser()
	ctx, cancel := context.WithTimeout(ctx, 170*time.Second)
	defer cancel()
	target, err := resolveBrowserTarget(ctx, ref)
	if err != nil {
		return nil, err
	}
	userAgent := chromeUserAgent(bm.version)
	deadline := time.Now().Add(140 * time.Second)

	// Open-access copies (institutional repositories, preprint servers, OA
	// journals) are resolved through OpenAlex / Semantic Scholar first: they
	// are free of bot walls and cover publishers whose own pages challenge
	// headless browsers.
	if result, ok := s.downloadPaperFromOA(ctx, target, userAgent, deadline); ok {
		return result, nil
	}

	// Fast path: fetch directly through Node's fetch (see fetchURLWithNode).
	// It clears bot walls that challenge Go/headless Chromium, so APS and
	// similar publishers download without opening the browser at all.
	if result, ok := s.downloadPaperDirectWithNode(ctx, target, userAgent, deadline); ok {
		return result, nil
	}

	s.browserPaperMu.Lock()
	defer s.browserPaperMu.Unlock()
	page, err := bm.workerPage(ctx)
	if err != nil {
		return nil, err
	}
	_ = page.Navigate(ctx, "about:blank", "")

	landing := target.Landing
	if landing == "" && target.DOI != "" {
		landing = "https://doi.org/" + target.DOI
	}

	finish := func(data []byte, filename, source string) *browserPaperResult {
		return &browserPaperResult{
			Bytes:    data,
			Filename: safePaperName(target, filename),
			DOI:      target.DOI,
			Title:    target.Title,
			Source:   source,
		}
	}

	// directFetch tries the URL from inside the current page and then with
	// Go's HTTP client carrying the browser cookies.
	directFetch := func(u, referer string) ([]byte, string, bool) {
		if cur, err := page.Location(ctx); err == nil && sameOrigin(cur, u) {
			if data, err := fetchPDFInPage(ctx, page, u, false); err == nil && len(data) > 0 {
				return data, "", true
			}
		}
		if data, filename, err := fetchPDFWithCookies(ctx, page, userAgent, u, referer); err == nil && len(data) > 0 {
			return data, filename, true
		}
		return nil, "", false
	}

	var challenge *browserChallengeError
	navigations := 0

	// resolveCandidate mirrors the desktop flow: fetch directly; if the
	// publisher answers with a bot wall or redirect, load it in the browser
	// and capture the final URL.
	resolveCandidate := func(u, referer string) ([]byte, string, bool) {
		if data, filename, ok := directFetch(u, referer); ok {
			return data, filename, true
		}
		if isSupplementaryURL(u) || navigations >= 2 || time.Now().After(deadline) {
			return nil, "", false
		}
		navigations++
		data, challengeErr := fetchViaNavigation(ctx, page, userAgent, u, referer, 25*time.Second)
		if challengeErr != nil {
			challenge = challengeErr
			return nil, "", false
		}
		if len(data) > 0 {
			return data, "", true
		}
		return nil, "", false
	}

	// A landing page that is itself a PDF link.
	if regexp.MustCompile(`(?i)\.pdf(?:$|[?#])`).MatchString(landing) {
		if data, filename, ok := resolveCandidate(landing, ""); ok {
			return finish(data, filename, landing), nil
		}
	}

	var probe browserProbe
	if landing != "" {
		loaded, err := loadLandingPage(ctx, page, landing, deadline, 40*time.Second)
		if err != nil {
			return nil, err
		}
		probe = loaded
		if challenge != nil {
			return nil, challenge
		}
		if loaded.Href != "" && loaded.Href != "about:blank" && strings.TrimSpace(loaded.Title) == "" && strings.TrimSpace(loaded.Text) == "" {
			// Redirected into a PDF viewer.
			referer := landing
			if data, err := fetchPDFInPage(ctx, page, "", true); err == nil && len(data) > 0 {
				return finish(data, "", loaded.Href), nil
			}
			if data, filename, ok := directFetch(loaded.Href, referer); ok {
				return finish(data, filename, loaded.Href), nil
			}
		}
	}

	// Collect candidates: links on the rendered page, publisher-specific
	// guesses and IEEE's stampPDF endpoint.
	type candidate struct {
		url   string
		kind  string
		score int
	}
	var all []candidate
	seen := map[string]bool{}
	add := func(u, kind string) {
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		all = append(all, candidate{url: u, kind: kind, score: candidateScore(u, kind)})
	}
	for _, item := range probe.URLs {
		add(item.URL, item.Kind)
	}
	doi := target.DOI
	if doi == "" {
		doi = normalizeDOI(probe.Href)
		if doi == "" {
			doi = normalizeDOI(landing)
		}
	}
	if doi != "" {
		for _, guess := range directPdfURLs(doi) {
			add(guess, "guess")
		}
	}
	if ieee := ieeePdfURL(probe.Href); ieee != "" {
		add(ieee, "guess")
	} else if ieee := ieeePdfURL(landing); ieee != "" {
		add(ieee, "guess")
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].score > all[j].score })

	referer := probe.Href
	if referer == "" {
		referer = landing
	}
	var ordered []candidate
	for _, c := range all {
		if !isSupplementaryURL(c.url) {
			ordered = append(ordered, c)
		}
	}
	for _, c := range all {
		if isSupplementaryURL(c.url) {
			ordered = append(ordered, c)
		}
	}
	for i, c := range ordered {
		if time.Now().After(deadline) || i >= 12 {
			break
		}
		if data, filename, ok := resolveCandidate(c.url, referer); ok {
			return finish(data, filename, c.url), nil
		}
		if challenge != nil {
			return nil, challenge
		}
	}

	if challenge == nil && browserChallengeRe.MatchString(probeLabel(probe)) {
		challenge = &browserChallengeError{
			URL:     probe.Href,
			Title:   probe.Title,
			Message: "出版商页面要求人机验证，自动下载没有通过。请在 NeoRead 的内置浏览器中打开出版社页面完成验证，然后回来重试导入。",
		}
	}
	if challenge != nil {
		return nil, challenge
	}
	return nil, errors.New("未能自动下载 PDF：出版商页面可能要求登录或机构未订阅该期刊。可在 NeoRead 的内置浏览器中打开论文页面下载后，再选择 PDF 文件导入书库。")
}

// browserDownloadRequest is the POST /api/papers/browser-download payload.
type browserDownloadRequest struct {
	Ref           string `json:"ref"`
	Folder        string `json:"folder"`
	SmartCategory string `json:"smartCategory"`
	Library       string `json:"library"`
	AllowLarge    bool   `json:"allowLarge"`
}

// browserDownloadPaper downloads a paper through the built-in browser and
// imports it into the library. It is the web/NAS counterpart of the desktop
// app's hidden-browser download.
func (s *Server) browserDownloadPaper(w http.ResponseWriter, r *http.Request) {
	var v browserDownloadRequest
	if !decode(w, r, &v) {
		return
	}
	ref := strings.TrimSpace(v.Ref)
	if ref == "" {
		fail(w, 400, "请填写 DOI、论文链接或标题")
		return
	}
	library := v.Library
	if library == "" {
		library = "papers"
	}
	if !validLibrary(library) {
		fail(w, 400, "未知书库")
		return
	}
	if _, err := s.importCategoryTags(library, v.Folder, v.SmartCategory); err != nil {
		fail(w, 400, err.Error())
		return
	}
	result, err := s.downloadPaperWithBrowser(r.Context(), ref)
	if err != nil {
		var challenge *browserChallengeError
		if errors.As(err, &challenge) {
			pendingTitle := challenge.Title
			if browserChallengeRe.MatchString(pendingTitle) {
				pendingTitle = ""
			}
			s.setPendingImport(&pendingImport{
				Ref: ref, Library: library, Folder: v.Folder, SmartCategory: v.SmartCategory,
				AllowLarge: v.AllowLarge, Title: pendingTitle, Landing: challenge.URL, Created: time.Now(),
			})
			respond(w, http.StatusConflict, map[string]any{
				"error": challenge.Message,
				"code":  "browser_challenge",
				"url":   challenge.URL,
				"title": challenge.Title,
			})
			return
		}
		if r.Context().Err() != nil {
			fail(w, 504, "自动下载超时，请稍后重试")
			return
		}
		// Keep the request around as well: if the reader opens the paper in
		// the built-in browser and reaches the PDF there, the panel imports it
		// into the same library/folder.
		landing := ""
		if doi := normalizeDOI(ref); doi != "" {
			landing = "https://doi.org/" + doi
		}
		s.setPendingImport(&pendingImport{
			Ref: ref, Library: library, Folder: v.Folder, SmartCategory: v.SmartCategory,
			AllowLarge: v.AllowLarge, Landing: landing, Created: time.Now(),
		})
		fail(w, 502, err.Error())
		return
	}
	temp, err := os.CreateTemp(s.Store.Root, "import-*")
	if err != nil {
		fail(w, 500, "无法保存文件")
		return
	}
	defer os.Remove(temp.Name())
	if _, err = temp.Write(result.Bytes); err == nil {
		err = temp.Close()
	} else {
		_ = temp.Close()
	}
	if err != nil {
		fail(w, 500, "无法保存文件")
		return
	}
	d, status, err := s.importFileToCategory(r.Context(), temp.Name(), result.Filename, library, v.AllowLarge, v.Folder, v.SmartCategory)
	var large importError
	if errors.As(err, &large) && large.code != "" {
		respond(w, status, map[string]any{"error": large.message, "code": large.code, "pages": large.pages})
		return
	}
	if err != nil {
		fail(w, status, err.Error())
		return
	}
	if d.Library == "papers" {
		reference := result.DOI
		if reference == "" {
			reference = result.Title
		}
		if reference == "" {
			reference = ref
		}
		lctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		ids := scholar.Detect(reference)
		if ids.DOI == "" && ids.ArXiv == "" && !strings.HasPrefix(strings.ToLower(reference), "10.") {
			ids.Title = reference
		}
		if found, lookupErr := s.lookupScholar(lctx, d.ID, ids); lookupErr == nil && found.Title != "" {
			if updated, applyErr := s.applyFound(d.ID, fromScholar(found), found.Title, "lookup", "done"); applyErr == nil {
				d = updated
			}
		}
		cancel()
	}
	if status < 300 {
		s.connectorRevision.Add(1)
	}
	respond(w, status, d)
}
