package neoread

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Open-access PDF lookup.
//
// Many papers rejected by a publisher's bot wall still have a freely
// downloadable copy indexed by OpenAlex (institutional repositories, preprint
// servers, OA journals) or Semantic Scholar. Those hosts rarely challenge
// clients, so trying them first turns a large share of failures into
// immediate downloads.

type oaWorkLocation struct {
	PDFURL         string `json:"pdf_url"`
	LandingPageURL string `json:"landing_page_url"`
	IsOA           bool   `json:"is_oa"`
}

type oaWork struct {
	Title           string            `json:"title"`
	DisplayName     string            `json:"display_name"`
	BestOALocation  *oaWorkLocation   `json:"best_oa_location"`
	PrimaryLocation *oaWorkLocation   `json:"primary_location"`
	OpenAccess      struct {
		OAURL string `json:"oa_url"`
	} `json:"open_access"`
	Locations []oaWorkLocation `json:"locations"`
}

func oaHTTPGetJSON(ctx context.Context, rawURL string, out any) error {
	client := browserHTTPClient(10 * time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "NeoRead/1.0 (paper import; mailto:neoread@example.com)")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return io.ErrUnexpectedEOF
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

func appendOAWorkURLs(out *[]string, seen map[string]bool, w *oaWork) {
	push := func(raw string) {
		raw = strings.TrimSpace(strings.ReplaceAll(raw, "\\/", "/"))
		if raw == "" || seen[raw] {
			return
		}
		low := strings.ToLower(raw)
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			return
		}
		if strings.Contains(low, "doi.org/10.") {
			return
		}
		seen[raw] = true
		*out = append(*out, raw)
	}
	if w.BestOALocation != nil && w.BestOALocation.PDFURL != "" {
		push(w.BestOALocation.PDFURL)
	}
	if w.PrimaryLocation != nil && w.PrimaryLocation.PDFURL != "" {
		push(w.PrimaryLocation.PDFURL)
	}
	for i := range w.Locations {
		if w.Locations[i].PDFURL != "" {
			push(w.Locations[i].PDFURL)
		}
	}
}

func openAlexPDFURLs(ctx context.Context, doi, title string) []string {
	var urls []string
	seen := map[string]bool{}
	if doi != "" {
		var work oaWork
		u := "https://api.openalex.org/works/doi:" + doi
		if oaHTTPGetJSON(ctx, u, &work) == nil {
			appendOAWorkURLs(&urls, seen, &work)
		}
		return urls
	}
	if strings.TrimSpace(title) == "" {
		return nil
	}
	var page struct {
		Results []oaWork `json:"results"`
	}
	u := "https://api.openalex.org/works?per-page=5&search=" + url.QueryEscape(title)
	if oaHTTPGetJSON(ctx, u, &page) != nil {
		return nil
	}
	for i := range page.Results {
		name := page.Results[i].Title
		if name == "" {
			name = page.Results[i].DisplayName
		}
		if titleSimilarity(title, name) < 0.6 {
			continue
		}
		appendOAWorkURLs(&urls, seen, &page.Results[i])
		break
	}
	return urls
}

func semanticScholarPDFURLs(ctx context.Context, doi string) []string {
	if doi == "" {
		return nil
	}
	var paper struct {
		OpenAccessPdf struct {
			URL string `json:"url"`
		} `json:"openAccessPdf"`
	}
	u := "https://api.semanticscholar.org/graph/v1/paper/DOI:" + doi + "?fields=openAccessPdf"
	if oaHTTPGetJSON(ctx, u, &paper) != nil {
		return nil
	}
	if paper.OpenAccessPdf.URL == "" {
		return nil
	}
	return []string{paper.OpenAccessPdf.URL}
}

func oaPDFURLs(ctx context.Context, doi, title string) []string {
	seen := map[string]bool{}
	var urls []string
	add := func(list []string) {
		for _, u := range list {
			if u == "" || seen[u] {
				continue
			}
			seen[u] = true
			urls = append(urls, u)
		}
	}
	add(openAlexPDFURLs(ctx, doi, title))
	if len(urls) < 2 && doi != "" {
		add(semanticScholarPDFURLs(ctx, doi))
	}
	if len(urls) > 6 {
		urls = urls[:6]
	}
	return urls
}

func (s *Server) downloadPaperFromOA(ctx context.Context, target browserTarget, userAgent string, deadline time.Time) (*browserPaperResult, bool) {
	lookupCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	urls := oaPDFURLs(lookupCtx, target.DOI, target.Title)
	cancel()
	if len(urls) == 0 {
		return nil, false
	}
	tmp, err := os.CreateTemp("", "neoread-oa-*")
	if err != nil {
		return nil, false
	}
	path := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(path)

	for i, u := range urls {
		if i >= 4 || !time.Now().Before(deadline) || ctx.Err() != nil {
			break
		}
		res, err := fetchURLWithNode(ctx, u, "", userAgent, path, int64(maxImportBytes), 25*time.Second)
		if err != nil || res.TooLarge || res.Status < 200 || res.Status >= 300 {
			continue
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil || !isPDFBytes(data) {
			continue
		}
		filename := filenameFromDisposition(res.Disposition)
		if filename == "" {
			filename = filenameFromURL(res.URL)
		}
		if filename == "" {
			filename = filenameFromURL(u)
		}
		source := res.URL
		if source == "" {
			source = u
		}
		return &browserPaperResult{
			Bytes:    data,
			Filename: safePaperName(target, filename),
			DOI:      target.DOI,
			Title:    target.Title,
			Source:   source,
		}, true
	}
	return nil, false
}
