package neoread

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"neoread.local/server/internal/scholar"
)

// Importing a paper from the interactive browser panel.
//
// The server-side download flow cannot clear every publisher bot wall (some
// Cloudflare challenges never complete inside the container's Chromium). In
// that case the reader finishes verification in the panel and reaches the
// article page manually. Whatever page is on screen there, the server can
// still pull the PDF from it: the panel's page holds the clearance cookies,
// so the candidate PDF links are fetched either from inside that page or with
// its cookie jar, then imported into the library. This happens automatically
// when a pending import exists (after a 409 browser_challenge) or when the
// panel navigates to a PDF URL, and on demand through the panel's import
// command.

// pendingImport remembers the import request that hit a challenge so a PDF
// reached manually in the panel lands in the same library/folder.
type pendingImport struct {
	Ref           string
	Library       string
	Folder        string
	SmartCategory string
	AllowLarge    bool
	Title         string
	Landing       string
	Created       time.Time
}

const pendingImportTTL = 30 * time.Minute

func (s *Server) setPendingImport(p *pendingImport) {
	s.pendingImportMu.Lock()
	s.pendingImport = p
	s.pendingImportMu.Unlock()
}

func (s *Server) currentPendingImport() *pendingImport {
	s.pendingImportMu.Lock()
	defer s.pendingImportMu.Unlock()
	if s.pendingImport == nil {
		return nil
	}
	if time.Since(s.pendingImport.Created) > pendingImportTTL {
		s.pendingImport = nil
		return nil
	}
	cp := *s.pendingImport
	return &cp
}

func (s *Server) clearPendingImport() {
	s.pendingImportMu.Lock()
	s.pendingImport = nil
	s.pendingImportMu.Unlock()
}

var viewPDFURLRe = regexp.MustCompile(`(?i)(\.pdf(?:$|[?#])|/pdf/|pdfdirect|article-pdf|/content/pdf/|stamppdf|stamp\.jsp|getpdf\.jsp|viewmedia\.cfm|pdfft|pdfdownload|downloadpdf|fulltext\.pdf|/epdf/)`)

func looksLikePDFURL(raw string) bool {
	if raw == "" || strings.HasPrefix(raw, "about:") {
		return false
	}
	return viewPDFURLRe.MatchString(raw)
}

type viewCandidate struct {
	url   string
	score int
	extra bool
}

// viewCandidates collects PDF links on the rendered page plus publisher URL
// guesses for the DOI, ordered best first.
func viewCandidates(probe browserProbe, doi string) []viewCandidate {
	seen := map[string]bool{}
	var all []viewCandidate
	add := func(u, kind string) {
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		all = append(all, viewCandidate{url: u, score: candidateScore(u, kind), extra: isSupplementaryURL(u)})
	}
	for _, item := range probe.URLs {
		add(item.URL, item.Kind)
	}
	if doi != "" {
		for _, guess := range directPdfURLs(doi) {
			add(guess, "guess")
		}
	}
	if ieee := ieeePdfURL(probe.Href); ieee != "" {
		add(ieee, "guess")
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].extra != all[j].extra {
			return !all[i].extra
		}
		return all[i].score > all[j].score
	})
	if len(all) > 12 {
		all = all[:12]
	}
	return all
}

// importFromViewPage fetches the PDF of the page currently shown in the
// panel and imports it. When silent is true (automatic triggers) it returns
// nil without doing anything for pages that are not useful, and errors are
// left to the caller to ignore.
func (s *Server) importFromViewPage(ctx context.Context, v *browserView, silent bool) error {
	s.viewImportMu.Lock()
	defer s.viewImportMu.Unlock()
	page := v.page
	bm := s.browser()
	userAgent := chromeUserAgent(bm.version)

	probe, err := probePage(ctx, page)
	if err != nil {
		return fmt.Errorf("无法读取内置浏览器当前页面：%w", err)
	}
	href := strings.TrimSpace(probe.Href)
	if href == "" || href == "about:blank" {
		if silent {
			return nil
		}
		return errors.New("内置浏览器当前没有打开网页")
	}
	if browserChallengeRe.MatchString(probeLabel(probe)) {
		if silent {
			return nil
		}
		return errors.New("当前页面仍是人机验证或访问拦截页，请完成验证并进入论文页面后再导入")
	}

	doi := ""
	title := strings.TrimSpace(probe.Title)
	pending := s.currentPendingImport()
	// A pending import belongs to the paper that hit the challenge. If the
	// reader is now on a different paper, do not reuse its DOI for metadata;
	// only the panel's explicit import button proceeds, with page-derived
	// information.
	if pending != nil {
		pdoi := normalizeDOI(pending.Ref)
		pageDOI := normalizeDOI(href)
		mismatch := pdoi != "" && pageDOI != "" && !strings.EqualFold(pdoi, pageDOI)
		if !mismatch && pdoi == "" && pending.Title != "" && title != "" && titleSimilarity(pending.Title, title) < 0.4 {
			mismatch = true
		}
		if mismatch {
			if silent {
				return nil
			}
			pending = nil
		}
	}
	pdfViewer := title == "" && strings.TrimSpace(probe.Text) == ""
	if silent && pending == nil && !looksLikePDFURL(href) && !pdfViewer {
		return nil
	}
	if silent && s.viewImportLast == href && time.Since(s.viewImportAt) < 5*time.Second {
		return nil
	}
	s.viewImportLast = href
	s.viewImportAt = time.Now()

	ref := ""
	doi = normalizeDOI(href)
	if doi != "" {
		ref = doi
	}
	if ref == "" && title != "" {
		ref = title
	}
	if doi == "" && pending != nil {
		doi = normalizeDOI(pending.Ref)
	}
	if ref == "" && pending != nil {
		ref = pending.Ref
	}
	target := browserTarget{DOI: doi, Title: title, Landing: href}

	fetchAndImport := func(data []byte, filename, source string) error {
		return s.finishViewImport(ctx, v, pending, target, ref, data, filename, source)
	}

	// The page itself may already be the PDF (the reader followed a PDF link).
	if pdfViewer || looksLikePDFURL(href) {
		if data, err := fetchPDFInPage(ctx, page, "", true); err == nil && isPDFBytes(data) {
			return fetchAndImport(data, filenameFromURL(href), href)
		}
		if data, filename, err := fetchPDFWithCookies(ctx, page, userAgent, href, ""); err == nil && isPDFBytes(data) {
			return fetchAndImport(data, filename, href)
		}
		if pdfViewer {
			if silent {
				return nil
			}
			return errors.New("当前页面没有可下载的 PDF，请先打开论文的正文页面")
		}
	}

	candidates := viewCandidates(probe, doi)
	if len(candidates) == 0 {
		if silent {
			return nil
		}
		return errors.New("当前页面没有找到 PDF 链接，请在页面中打开论文正文或点击 PDF 按钮后再试")
	}
	for i, c := range candidates {
		if i >= 8 || ctx.Err() != nil {
			break
		}
		if sameOrigin(href, c.url) {
			if data, err := fetchPDFInPage(ctx, page, c.url, false); err == nil && isPDFBytes(data) {
				return fetchAndImport(data, filenameFromURL(c.url), c.url)
			}
		}
		if data, filename, err := fetchPDFWithCookies(ctx, page, userAgent, c.url, href); err == nil && isPDFBytes(data) {
			if filename == "" {
				filename = filenameFromURL(c.url)
			}
			return fetchAndImport(data, filename, c.url)
		}
	}
	if silent {
		return nil
	}
	return errors.New("当前页面没有取到 PDF：可能需要机构订阅或登录，请确认页面已显示论文正文")
}

// finishViewImport stores the bytes in the library and broadcasts the new
// document to the panel.
func (s *Server) finishViewImport(ctx context.Context, v *browserView, pending *pendingImport, target browserTarget, ref string, data []byte, filename, source string) error {
	library := "papers"
	folder, smartCategory := "", ""
	allowLarge := false
	if pending != nil {
		if validLibrary(pending.Library) && pending.Library != "" {
			library = pending.Library
		}
		folder, smartCategory = pending.Folder, pending.SmartCategory
		allowLarge = pending.AllowLarge
	}
	if _, err := s.importCategoryTags(library, folder, smartCategory); err != nil {
		return err
	}
	name := safePaperName(target, filename)
	if !strings.HasSuffix(strings.ToLower(name), ".pdf") {
		name += ".pdf"
	}
	temp, err := os.CreateTemp(s.Store.Root, "import-*")
	if err != nil {
		return errors.New("无法保存文件")
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if _, err = temp.Write(data); err == nil {
		err = temp.Close()
	} else {
		_ = temp.Close()
	}
	if err != nil {
		return errors.New("无法保存文件")
	}
	d, status, err := s.importFileToCategory(ctx, tempPath, name, library, allowLarge, folder, smartCategory)
	var large importError
	if errors.As(err, &large) && large.code != "" {
		return errors.New(large.message)
	}
	if err != nil {
		return err
	}
	if d.Library == "papers" && strings.TrimSpace(ref) != "" {
		lctx, cancel := context.WithTimeout(ctx, 25*time.Second)
		ids := scholar.Detect(ref)
		if ids.DOI == "" && ids.ArXiv == "" && !strings.HasPrefix(strings.ToLower(ref), "10.") {
			ids.Title = ref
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
	if pending != nil {
		s.clearPendingImport()
	}
	v.sendEvent(map[string]any{
		"type":  "imported",
		"id":    d.ID,
		"title": d.Title,
		"name":  name,
		"url":   source,
	})
	return nil
}

// sendEvent pushes one JSON control message to every attached panel client.
func (v *browserView) sendEvent(payload map[string]any) {
	msg, err := json.Marshal(payload)
	if err != nil {
		return
	}
	v.broadcast(msg)
}

// autoImport asks the server to import from the page currently on screen in
// the background; failures are expected (ordinary pages have no PDF) and are
// not reported to the reader.
func (v *browserView) autoImport() {
	if v.srv == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
		defer cancel()
		_ = v.srv.importFromViewPage(ctx, v, true)
	}()
}
