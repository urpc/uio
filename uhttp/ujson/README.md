# ujson

`github.com/urpc/uio/uhttp/ujson` provides symmetric HTTP JSON request decoding,
response encoding, and a pooled pointer-free dynamic JSON document tree (`Doc`)
for `uhttp`, built exclusively on the Go standard library (`encoding/json/v2` on
Go 1.27+ with automatic `encoding/json` fallback on Go 1.26 for typed Go values,
plus a unified single-pass RFC 8259 scanner and serializer for `Doc`) and zero
external dependencies.

## Quick start

### Struct binding and response serialization

```go
package main

import (
	"errors"
	"net/http"

	"github.com/urpc/uio/uhttp"
	"github.com/urpc/uio/uhttp/ujson"
)

type CreateItemReq struct {
	Name  string `json:"name"`
	Price int    `json:"price"`
}

type CreateItemResp struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Price int    `json:"price"`
}

func createItem(w uhttp.ResponseWriter, r *uhttp.Request) {
	var in CreateItemReq
	if err := ujson.Read(r, &in); err != nil {
		if errors.Is(err, uhttp.ErrBodyTooLarge) {
			uhttp.Error(w, "payload too large", uhttp.StatusContentTooLarge)
			return
		}
		uhttp.Error(w, "invalid json", uhttp.StatusBadRequest)
		return
	}
	_ = ujson.Write(w, http.StatusCreated, &CreateItemResp{
		ID:    1,
		Name:  in.Name,
		Price: in.Price,
	})
}
```

### Dynamic JSON payloads (`Doc`)

For API gateways, auditing, and dynamic transformations where the JSON schema is
not known at compile time, `Doc` parses JSON in a single non-recursive pass into
four flat, pointer-free slices (`nodes`, `members`, `elems`, and an owned byte
`slab`), eliminating per-object `map[string]any` allocations and GC pointer
scanning while storing an independent copy of every key, string, and number
(retaining escape-free strings and keys verbatim with wire quotes for
single-copy serialization, and unescaping `\` sequences in place):

```go
func transformDynamic(w uhttp.ResponseWriter, r *uhttp.Request) {
	doc := ujson.Acquire()
	defer ujson.Release(doc)

	if err := ujson.Read(r, doc); err != nil {
		uhttp.Error(w, "invalid json", uhttp.StatusBadRequest)
		return
	}

	// Reorder every array in the document in place with zero allocations.
	doc.WalkArrays(func(elems []ujson.NodeID) {
		for i, j := 0, len(elems)-1; i < j; i, j = i+1, j-1 {
			elems[i], elems[j] = elems[j], elems[i]
		}
	})

	_ = ujson.Write(w, uhttp.StatusOK, doc)
}
```

## Contracts and safety guarantees

- **Transactional response encoding**: `ujson.Write` serializes into a pooled
  buffer before setting `Content-Type` or calling `w.WriteHeader(code)`. If
  marshaling fails, `w` remains completely uncommitted so the handler can still
  send an error status.
- **Exact `Content-Length` framing**: `ujson.Write` sets an exact
  `Content-Length` on every body-bearing response (using a zero-allocation
  immutable digit table for responses `<= 64 KiB`), guaranteeing identical
  headers across `GET` and `HEAD` and preventing chunked fallback even under
  tight outbound buffer windows (streaming compression wrappers such as
  `middleware.CompressWith` automatically switch to `Content-Encoding: gzip`).
  Bodyless statuses (`204 No Content`, `304 Not Modified`) omit representation
  headers and body bytes; status codes outside `[200, 999]` return
  `ujson.ErrInvalidStatus` without mutating `w`.
- **Single-value & standard-library nesting guards**: `ujson.Read` rejects empty
  bodies, trailing tokens after the top-level JSON value, invalid UTF-8, and
  container nesting deeper than the Go standard library's built-in 10,000-level
  limit (returning `ujson.ErrTooDeep`), and propagates `uhttp.ErrBodyTooLarge` /
  `uhttp.ErrBodyTimeout` unchanged.
- **Owned-copy lifetime**: Every string and key in `Doc` is copied into `Doc`'s
  own byte slab during `Read` (never aliasing `uhttp`'s request buffer). Strings
  and slices returned by `Doc` methods remain valid until `Doc.Reset()` or
  `ujson.Release(doc)`.
- **Go 1.27+ vs Go 1.26 standard library semantics**: On Go 1.27+, typed
  decoding and fallback encoding use `encoding/json/v2` (with duplicate object
  names permitted per RFC 8259); on Go 1.26, typed values fall back to
  `encoding/json` (`SetEscapeHTML(false)`). `ujson.Write` accelerates common
  pointer-to-struct and slice responses via a cached reflection-compiled direct
  encoder that preserves the active standard library's exact string, float, and
  nil-slice rules while delegating maps, custom marshalers, embedded structs,
  and conditional tag options to the standard library. `*Doc` / `Doc` runs the
  same zero-allocation single-pass RFC 8259 scanner and slab serializer across
  both Go versions (and implements `json.Unmarshaler` / `json.Marshaler` as well
  as Go 1.27's `jsonv2.UnmarshalerFrom` / `jsonv2.MarshalerTo` when embedded
  inside structs).
