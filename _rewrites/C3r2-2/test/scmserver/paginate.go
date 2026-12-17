package scmserver

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// pageParams describes a provider's page-number pagination.
type pageParams struct {
	sizeParam   string // query parameter holding the page size
	defaultSize int
	maxSize     int
	linkHeader  bool // set a Link header
	gitlab      bool // set GitLab's X-* pagination headers
	totalCount  bool // set X-Total-Count (Gitea/Forgejo)
}

// pageWindow is the page of n items a request asks for.
type pageWindow struct {
	page   int
	size   int
	total  int
	pages  int
	lo, hi int // slice bounds
}

// paginate computes the page of n items the request asks for and sets the pagination headers.
func paginate(w http.ResponseWriter, r *http.Request, n int, pp pageParams) pageWindow {
	q := r.URL.Query()
	size := pp.defaultSize
	if v, err := strconv.Atoi(q.Get(pp.sizeParam)); err == nil && v > 0 {
		size = v
	}
	if pp.maxSize > 0 && size > pp.maxSize {
		size = pp.maxSize
	}
	if size <= 0 {
		size = 30
	}
	page := 1
	if v, err := strconv.Atoi(q.Get("page")); err == nil && v > 0 {
		page = v
	}
	pages := (n + size - 1) / size
	if pages == 0 {
		pages = 1
	}
	lo := (page - 1) * size
	if lo > n {
		lo = n
	}
	hi := lo + size
	if hi > n {
		hi = n
	}
	pw := pageWindow{page: page, size: size, total: n, pages: pages, lo: lo, hi: hi}

	h := w.Header()
	if pp.linkHeader {
		var links []string
		link := func(p int, rel string) {
			u := *r.URL
			u.Scheme = "https"
			u.Host = r.Host
			qq := u.Query()
			qq.Set("page", strconv.Itoa(p))
			qq.Set(pp.sizeParam, strconv.Itoa(size))
			u.RawQuery = qq.Encode()
			links = append(links, "<"+u.String()+`>; rel="`+rel+`"`)
		}
		if page < pages {
			link(page+1, "next")
		}
		if page > 1 {
			prev := page - 1
			if prev > pages {
				prev = pages
			}
			link(prev, "prev")
		}
		if pages > 1 {
			link(1, "first")
			link(pages, "last")
		}
		if len(links) > 0 {
			h.Set("Link", strings.Join(links, ", "))
		}
	}
	if pp.gitlab {
		h.Set("X-Page", strconv.Itoa(page))
		h.Set("X-Per-Page", strconv.Itoa(size))
		h.Set("X-Total", strconv.Itoa(n))
		h.Set("X-Total-Pages", strconv.Itoa(pages))
		next, prev := "", ""
		if page < pages {
			next = strconv.Itoa(page + 1)
		}
		if page > 1 {
			prev = strconv.Itoa(page - 1)
		}
		h.Set("X-Next-Page", next)
		h.Set("X-Prev-Page", prev)
	}
	if pp.totalCount {
		h.Set("X-Total-Count", strconv.Itoa(n))
	}
	return pw
}

// pageSlice returns the window of items.
func pageSlice[T any](items []T, pw pageWindow) []T {
	out := make([]T, 0, pw.hi-pw.lo)
	return append(out, items[pw.lo:pw.hi]...)
}

// absURL returns an absolute URL with the given path and query on base.
func absURL(base, path string, q url.Values) string {
	u := base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}
