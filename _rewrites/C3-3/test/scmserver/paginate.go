package scmserver

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// pageRequest is a page-number pagination request.
type pageRequest struct {
	sizeParam string
	page      int
	perPage   int
}

// parsePage reads the 1-based page and the page size from the query, applying the default and the maximum.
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
	return pageRequest{sizeParam: sizeParam, page: page, perPage: per}
}

// totalPages returns the number of pages for total items (at least 1).
func (pr pageRequest) totalPages(total int) int {
	if total <= 0 {
		return 1
	}
	return (total + pr.perPage - 1) / pr.perPage
}

// slice returns the items of the requested page.
func pageSlice[T any](items []T, pr pageRequest) []T {
	start := (pr.page - 1) * pr.perPage
	if start >= len(items) {
		return []T{}
	}
	end := min(start+pr.perPage, len(items))
	return items[start:end]
}

// setLinkHeader sets the Link header with next, prev, first and last relations.
func setLinkHeader(w http.ResponseWriter, r *http.Request, pr pageRequest, total int) {
	pages := pr.totalPages(total)
	link := func(page int, rel string) string {
		u := url.URL{Scheme: "https", Host: r.Host, Path: r.URL.Path}
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(page))
		q.Set(pr.sizeParam, strconv.Itoa(pr.perPage))
		u.RawQuery = q.Encode()
		return "<" + u.String() + `>; rel="` + rel + `"`
	}
	var parts []string
	if pr.page < pages {
		parts = append(parts, link(pr.page+1, "next"))
	}
	if pr.page > 1 {
		parts = append(parts, link(min(pr.page-1, pages), "prev"))
	}
	if pages > 1 {
		parts = append(parts, link(1, "first"), link(pages, "last"))
	}
	if len(parts) > 0 {
		w.Header().Set("Link", strings.Join(parts, ", "))
	}
}

// setGitLabPageHeaders sets GitLab's X-Page family of headers plus the Link header.
func setGitLabPageHeaders(w http.ResponseWriter, r *http.Request, pr pageRequest, total int) {
	pages := pr.totalPages(total)
	h := w.Header()
	h.Set("X-Page", strconv.Itoa(pr.page))
	h.Set("X-Per-Page", strconv.Itoa(pr.perPage))
	h.Set("X-Total", strconv.Itoa(total))
	h.Set("X-Total-Pages", strconv.Itoa(pages))
	if pr.page < pages {
		h.Set("X-Next-Page", strconv.Itoa(pr.page+1))
	} else {
		h.Set("X-Next-Page", "")
	}
	if pr.page > 1 {
		h.Set("X-Prev-Page", strconv.Itoa(pr.page-1))
	} else {
		h.Set("X-Prev-Page", "")
	}
	setLinkHeader(w, r, pr, total)
}
