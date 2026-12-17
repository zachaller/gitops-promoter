package scmserver

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// pager describes one page of a page-number paginated collection.
type pager struct {
	page       int // 1-based
	perPage    int
	total      int
	totalPages int
}

// newPager reads the page and per-page parameters of r. perPageParam names the page size parameter.
func newPager(r *http.Request, perPageParam string, def, maxPerPage, total int) pager {
	perPage := queryInt(r, perPageParam, def)
	if perPage <= 0 {
		perPage = def
	}
	if perPage > maxPerPage {
		perPage = maxPerPage
	}
	page := queryInt(r, "page", 1)
	if page < 1 {
		page = 1
	}
	totalPages := (total + perPage - 1) / perPage
	if totalPages == 0 {
		totalPages = 1
	}
	return pager{page: page, perPage: perPage, total: total, totalPages: totalPages}
}

// bounds returns the slice bounds of the current page.
func (p pager) bounds() (int, int) {
	start := (p.page - 1) * p.perPage
	if start > p.total {
		start = p.total
	}
	end := start + p.perPage
	if end > p.total {
		end = p.total
	}
	return start, end
}

// pageOf returns the items of the current page.
func pageOf[T any](p pager, items []T) []T {
	start, end := p.bounds()
	return items[start:end]
}

// setLink sets the Link header for the page.
func (p pager) setLink(w http.ResponseWriter, r *http.Request, perPageParam string) {
	link := func(page int, rel string) string {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(page))
		q.Set(perPageParam, strconv.Itoa(p.perPage))
		return fmt.Sprintf("<%s%s?%s>; rel=%q", baseURL(r), r.URL.Path, q.Encode(), rel)
	}
	var links []string
	if p.page < p.totalPages {
		links = append(links, link(p.page+1, "next"))
	}
	if p.page > 1 {
		links = append(links, link(p.page-1, "prev"))
	}
	if p.totalPages > 1 {
		links = append(links, link(1, "first"), link(p.totalPages, "last"))
	}
	if len(links) > 0 {
		w.Header().Set("Link", strings.Join(links, ", "))
	}
}

// setGitLabHeaders sets GitLab's pagination headers.
func (p pager) setGitLabHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Page", strconv.Itoa(p.page))
	h.Set("X-Per-Page", strconv.Itoa(p.perPage))
	h.Set("X-Total", strconv.Itoa(p.total))
	h.Set("X-Total-Pages", strconv.Itoa(p.totalPages))
	next, prev := "", ""
	if p.page < p.totalPages {
		next = strconv.Itoa(p.page + 1)
	}
	if p.page > 1 {
		prev = strconv.Itoa(p.page - 1)
	}
	h.Set("X-Next-Page", next)
	h.Set("X-Prev-Page", prev)
}
