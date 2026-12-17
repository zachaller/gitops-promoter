package scmserver

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// pageRequest is a parsed page-number pagination request.
type pageRequest struct {
	page    int // 1-based
	perPage int
}

// parsePage reads the 1-based page and the page size parameter sizeParam (default def, capped at max).
func parsePage(r *http.Request, sizeParam string, def, maxSize int) pageRequest {
	q := r.URL.Query()
	page, err := strconv.Atoi(q.Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	per, err := strconv.Atoi(q.Get(sizeParam))
	if err != nil || per < 1 {
		per = def
	}
	if per > maxSize {
		per = maxSize
	}
	return pageRequest{page: page, perPage: per}
}

// lastPage returns the number of pages for total items (at least 1).
func (p pageRequest) lastPage(total int) int {
	if total <= 0 {
		return 1
	}
	return (total + p.perPage - 1) / p.perPage
}

// pageSlice returns the items of the requested page.
func pageSlice[T any](items []T, p pageRequest) []T {
	start := (p.page - 1) * p.perPage
	if start >= len(items) {
		return []T{}
	}
	end := start + p.perPage
	if end > len(items) {
		end = len(items)
	}
	return items[start:end]
}

// pageURL returns the absolute URL of the request with page set to page.
func pageURL(r *http.Request, sizeParam string, perPage, page int) string {
	q := cloneValues(r.URL.Query())
	q.Set("page", strconv.Itoa(page))
	if sizeParam != "" {
		q.Set(sizeParam, strconv.Itoa(perPage))
	}
	return "https://" + r.Host + r.URL.EscapedPath() + "?" + q.Encode()
}

func cloneValues(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

// setLinkHeader sets a Link header with next/prev and, when there is more than one page, first/last relations.
func setLinkHeader(w http.ResponseWriter, r *http.Request, sizeParam string, p pageRequest, total int) {
	last := p.lastPage(total)
	var links []string
	if p.page < last {
		links = append(links, fmt.Sprintf(`<%s>; rel="next"`, pageURL(r, sizeParam, p.perPage, p.page+1)))
	}
	if p.page > 1 {
		prev := p.page - 1
		if prev > last {
			prev = last
		}
		links = append(links, fmt.Sprintf(`<%s>; rel="prev"`, pageURL(r, sizeParam, p.perPage, prev)))
	}
	if last > 1 {
		links = append(links,
			fmt.Sprintf(`<%s>; rel="first"`, pageURL(r, sizeParam, p.perPage, 1)),
			fmt.Sprintf(`<%s>; rel="last"`, pageURL(r, sizeParam, p.perPage, last)))
	}
	if len(links) > 0 {
		w.Header().Set("Link", strings.Join(links, ", "))
	}
}

// setGitLabPageHeaders sets GitLab's pagination headers in addition to the Link header.
func setGitLabPageHeaders(w http.ResponseWriter, r *http.Request, p pageRequest, total int) {
	last := p.lastPage(total)
	setLinkHeader(w, r, "per_page", p, total)
	h := w.Header()
	h.Set("X-Page", strconv.Itoa(p.page))
	h.Set("X-Per-Page", strconv.Itoa(p.perPage))
	h.Set("X-Total", strconv.Itoa(total))
	h.Set("X-Total-Pages", strconv.Itoa(last))
	next := ""
	if p.page < last {
		next = strconv.Itoa(p.page + 1)
	}
	prev := ""
	if p.page > 1 {
		prev = strconv.Itoa(p.page - 1)
	}
	h.Set("X-Next-Page", next)
	h.Set("X-Prev-Page", prev)
}
