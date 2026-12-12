package cli

// How a document becomes a path on the site: the url_paths template and
// trailing_slash of the profile, and the relationships a template follows.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/KLIXPERT-io/pay-cli/internal/apierr"
	"github.com/KLIXPERT-io/pay-cli/internal/payload"
	"github.com/KLIXPERT-io/pay-cli/internal/payload/query"
)

// urlRoute is what resolveFrontendPath needs besides the document.
type urlRoute struct {
	// Template is url_paths.<collection>; "" leaves the path to be inferred.
	Template string
	// TrailingSlash ends every path in "/" (the profile's trailing_slash).
	TrailingSlash bool
	Locale        string
	// Follow reads the document a relationship field names by its id. field
	// is the path in collection; target is the collection the template named,
	// or "" to take it from the schema. It returns the document and its
	// collection. nil means relationships cannot be followed.
	Follow func(collection, field, target string, id any) (payload.Doc, string, error)
}

// relatedReadError is a related document that could not be read for a reason
// other than not existing (network, access, unknown collection). Index sync
// stops on it: carrying on would store pages without their URL.
type relatedReadError struct{ err error }

func (e *relatedReadError) Error() string { return e.err.Error() }
func (e *relatedReadError) Unwrap() error { return e.err }

// templateValue reads one {placeholder} of a url_paths template from a
// document. A segment is a field name, an index into a list (negative counts
// from the end) or "field:collection", which names the collection of a
// relationship the document only holds the id of.
func templateValue(collection string, doc payload.Doc, key string, r urlRoute) (string, error) {
	var (
		cur    any = map[string]any(doc)
		field  []string
		target string
	)
	missing := fmt.Errorf("{%s} has no value", key)
	segs := strings.Split(key, ".")
	for i, seg := range segs {
		name, named, _ := strings.Cut(seg, ":")
		if named != "" {
			target = named
		}
		switch v := cur.(type) {
		case []any:
			n, err := strconv.Atoi(name)
			if err != nil {
				return "", missing
			}
			if n < 0 {
				n += len(v)
			}
			if n < 0 || n >= len(v) {
				return "", missing
			}
			cur = v[n]
		case map[string]any:
			next, ok := v[name]
			if !ok {
				return "", missing
			}
			cur = next
			field = append(field, name)
		default:
			return "", missing
		}
		if i == len(segs)-1 {
			break
		}
		// More to read: a relationship has to become its document.
		var id any
		to := target
		switch v := cur.(type) {
		case string, float64, json.Number, int, int64:
			id = v
		case map[string]any:
			rel, ok := v["relationTo"].(string)
			if !ok || v["value"] == nil {
				continue
			}
			if next, _, _ := strings.Cut(segs[i+1], ":"); next == "relationTo" || next == "value" {
				continue
			}
			if populated, ok := v["value"].(map[string]any); ok {
				cur, collection, field, target = populated, rel, nil, ""
				continue
			}
			id, to = v["value"], rel
		default:
			continue
		}
		if id == "" || r.Follow == nil {
			return "", missing
		}
		related, coll, err := r.Follow(collection, strings.Join(field, "."), to, id)
		if err != nil {
			return "", fmt.Errorf("{%s}: %w", key, err)
		}
		cur, collection, field, target = map[string]any(related), coll, nil, ""
	}
	s, ok := scalarString(cur)
	if !ok {
		return "", missing
	}
	return s, nil
}

// routeEscaper is pathEscaper for url_paths: a value that is itself a path
// ("/italien/sardinien", a nested-docs breadcrumb url) keeps its slashes.
func routeEscaper(key, value string, inQuery bool) string {
	if inQuery || !strings.HasPrefix(value, "/") {
		return pathEscaper(key, value, inQuery)
	}
	segs := strings.Split(value, "/")
	for i := range segs {
		segs[i] = url.PathEscape(segs[i])
	}
	return strings.Join(segs, "/")
}

// withSlash ends the path part of p in "/", before any query or fragment.
func withSlash(p string) string {
	end := strings.IndexAny(p, "?#")
	if end < 0 {
		end = len(p)
	}
	if strings.HasSuffix(p[:end], "/") {
		return p
	}
	return p[:end] + "/" + p[end:]
}

// relatedDocs follows the relationships of url_paths templates for one run,
// reading each related document once.
type relatedDocs struct {
	ctx    context.Context
	d      *Deps
	client *payload.Client
	locale string
	docs   map[string]relatedDoc
}

type relatedDoc struct {
	doc payload.Doc
	err error
}

func newRelatedDocs(ctx context.Context, d *Deps, client *payload.Client, locale string) *relatedDocs {
	return &relatedDocs{ctx: ctx, d: d, client: client, locale: locale, docs: map[string]relatedDoc{}}
}

func (r *relatedDocs) follow(collection, field, target string, id any) (payload.Doc, string, error) {
	if target == "" {
		t, err := r.d.collection(r.ctx, collection)
		if err != nil {
			return nil, "", &relatedReadError{err}
		}
		if t.Shard != nil {
			if f, ok := t.Shard.Field(field); ok && len(f.RelationTo) == 1 {
				target = f.RelationTo[0]
			}
		}
		if target == "" {
			return nil, "", fmt.Errorf("%s.%s holds only an id and the schema does not say of which collection: "+
				"name it in the template as {%s:<collection>.<field>}", collection, field, field)
		}
	}
	idStr, ok := scalarString(id)
	if !ok {
		return nil, "", fmt.Errorf("%s.%s is not an id", collection, field)
	}
	key := target + "/" + idStr
	got, ok := r.docs[key]
	if !ok {
		got = r.read(target, idStr)
		r.docs[key] = got
	}
	return got.doc, target, got.err
}

func (r *relatedDocs) read(collection, id string) relatedDoc {
	t, err := r.d.collection(r.ctx, collection)
	if err != nil {
		return relatedDoc{err: &relatedReadError{err}}
	}
	doc, _, err := r.client.Get(r.ctx, t.Slug, id, query.Params{Depth: query.IntPtr(0), Locale: r.locale},
		payload.WithClassify(classifyFor(t, r.d.cfg(), nil)), payload.WithKnownRoute())
	if err != nil {
		var e *apierr.Error
		if errors.As(err, &e) && e.Code == apierr.CodeDocNotFound {
			return relatedDoc{err: fmt.Errorf("%s %s does not exist", t.Slug, id)}
		}
		return relatedDoc{err: &relatedReadError{err}}
	}
	return relatedDoc{doc: doc}
}
