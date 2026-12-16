package httpapi

import (
	"net/http"
	"strings"

	"github.com/srcfl/myllra/internal/jsonx"
)

// The router does what axum's (matchit's) did, so that every path answers as before:
//
//   - It matches the path as it came, still percent-encoded: /api/v1/m%65 is not /api/v1/me.
//     It never cleans a path or redirects; a trailing slash, an empty segment or a dot segment
//     is just a path that may match nothing.
//   - A {param} takes one whole segment and is handed to the handler percent-decoded. It may be
//     empty between two slashes (/api/v1/channels//messages) but not at the end (/in/).
//   - A static segment wins over a {param} at the same place.
//   - HEAD runs the GET handler where there is no HEAD route.
//   - A path with no route is 404; a path with a route but not for this method is 405 with an
//     Allow header that lists the methods in the order the table gives them, as axum did.

// route is one entry of the route table.
type route struct {
	// method is the HTTP method; empty takes every method (axum's any()).
	method  string
	pattern string
	// stream marks an answer that is sent as it goes (server-sent events). It is not buffered,
	// and it is not cut off after 35 seconds.
	stream bool
	// upload marks a route whose body is a file: it may be up to MYLLRA_ATTACHMENT_MAX_BYTES,
	// not 64 KiB. uploadForm marks one whose body is a form with a file in it: it may be that
	// and 64 KiB more, for the form's other fields.
	upload     bool
	uploadForm bool
	// cacheable marks a file that is the same for everyone and holds nothing of anyone's: its
	// handler says how long a cache may keep it.
	cacheable bool
	handle    endpoint
}

// resource is everything the table has for one pattern.
type resource struct {
	pattern  string
	byMethod map[string]*route
	// any is the route for every method, if there is one.
	any *route
	// allow is the Allow header of a 405: the methods in table order, GET followed by HEAD.
	allow string
}

// node is one segment of the patterns, in a tree.
type node struct {
	static map[string]*node
	param  *node
	// name is the parameter's name when this node is a {param}.
	name string
	res  *resource
}

type router struct {
	root node
}

func newRouter(routes []route) *router {
	rt := &router{}
	for i := range routes {
		rt.add(&routes[i])
	}
	return rt
}

func (rt *router) add(r *route) {
	if !strings.HasPrefix(r.pattern, "/") {
		panic("httpapi: a pattern starts with /: " + r.pattern)
	}
	n := &rt.root
	for _, seg := range strings.Split(r.pattern[1:], "/") {
		if name, ok := paramName(seg); ok {
			if n.param == nil {
				n.param = &node{name: name}
			} else if n.param.name != name {
				panic("httpapi: two names for one parameter in " + r.pattern)
			}
			n = n.param
			continue
		}
		if n.static == nil {
			n.static = map[string]*node{}
		}
		next := n.static[seg]
		if next == nil {
			next = &node{}
			n.static[seg] = next
		}
		n = next
	}
	if n.res == nil {
		n.res = &resource{pattern: r.pattern, byMethod: map[string]*route{}}
	}
	res := n.res
	if r.method == "" {
		if res.any != nil {
			panic("httpapi: two routes for every method of " + r.pattern)
		}
		res.any = r
		return
	}
	if res.byMethod[r.method] != nil {
		panic("httpapi: two routes for " + r.method + " " + r.pattern)
	}
	res.byMethod[r.method] = r
	for _, m := range allowedBy(r.method) {
		if !strings.Contains(res.allow, m) {
			if res.allow != "" {
				res.allow += ","
			}
			res.allow += m
		}
	}
}

func allowedBy(method string) []string {
	if method == http.MethodGet {
		return []string{http.MethodGet, http.MethodHead}
	}
	return []string{method}
}

func paramName(seg string) (string, bool) {
	if len(seg) > 2 && seg[0] == '{' && seg[len(seg)-1] == '}' {
		return seg[1 : len(seg)-1], true
	}
	return "", false
}

// found is what the router found for a request.
type found struct {
	res *resource
	// params are name, raw value pairs, in path order.
	params []string
	// route is nil when the method has no route here (405), or when res is nil (404).
	route *route
}

// lookup finds the route for a method and a raw (still escaped) path.
func (rt *router) lookup(method, path string) found {
	if path == "" {
		path = "/" // an absolute-form target with no path
	}
	if !strings.HasPrefix(path, "/") {
		return found{} // "*" and the like
	}
	segs := strings.Split(path[1:], "/")
	var params []string
	res := rt.root.match(segs, &params)
	if res == nil {
		return found{}
	}
	f := found{res: res, params: params}
	switch {
	case res.byMethod[method] != nil:
		f.route = res.byMethod[method]
	case method == http.MethodHead && res.byMethod[http.MethodGet] != nil:
		f.route = res.byMethod[http.MethodGet]
	default:
		f.route = res.any
	}
	return f
}

// match walks segs, static segments first and {param} after, going back when a static branch
// leads nowhere.
func (n *node) match(segs []string, params *[]string) *resource {
	if len(segs) == 0 {
		return n.res
	}
	seg, rest := segs[0], segs[1:]
	if next := n.static[seg]; next != nil {
		if res := next.match(rest, params); res != nil {
			return res
		}
	}
	// A parameter may be empty between two slashes, never as the last segment.
	if n.param != nil && (seg != "" || len(rest) > 0) {
		mark := len(*params)
		*params = append(*params, n.param.name, seg)
		if res := n.param.match(rest, params); res != nil {
			return res
		}
		*params = (*params)[:mark]
	}
	return nil
}

// setPathValues hands the parameters to the handler, percent-decoded once, as axum's Path did
// (percent_encoding::percent_decode). That is the only decoding a path value gets: the handlers
// read it through httpx.PathString, so /messages/%2531 has the id %31, not 1. A value that does
// not decode to UTF-8 is kept as it is; the handler refuses it with 400 when it reads it, after
// the caller is known, as axum's Path extractor did.
func setPathValues(r *http.Request, params []string) {
	for i := 0; i+1 < len(params); i += 2 {
		value := params[i+1]
		if strings.Contains(value, "%") {
			value = string(jsonx.PercentDecode(value))
		}
		r.SetPathValue(params[i], value)
	}
}
