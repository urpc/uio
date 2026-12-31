/*
 * Copyright 2024 the urpc project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package ujson

import (
	"bytes"
	"encoding/binary"
	"errors"
	"iter"
	"math"
	"math/bits"
	"unsafe"

	"github.com/urpc/uio/internal/plocal"
)

// NodeID identifies one node inside a [Doc]. It is a 0-based value index into
// the document's flat node table; InvalidNode denotes an empty or out-of-range
// handle.
type NodeID uint32

// InvalidNode is the sentinel returned by [Doc.Root] when a document is empty.
const InvalidNode NodeID = math.MaxUint32

// Kind classifies a JSON node stored in a [Doc].
type Kind uint8

const (
	KindNull Kind = iota
	KindBool
	KindNumber
	KindString
	KindArray
	KindObject
)

func (k Kind) String() string {
	switch k {
	case KindNull:
		return "null"
	case KindBool:
		return "bool"
	case KindNumber:
		return "number"
	case KindString:
		return "string"
	case KindArray:
		return "array"
	case KindObject:
		return "object"
	default:
		return "invalid"
	}
}

// Member represents one key-value pair of a JSON object in a [Doc].
// Key points into the document's owned string slab and remains valid until the
// Doc is reset or released.
type Member struct {
	Key   string
	Value NodeID
}

// docNode is 12 bytes and completely pointer-free so the Go garbage collector
// scans Doc's backing arrays in O(1) time regardless of document node count.
type docNode struct {
	kind Kind
	bval uint8  // KindBool: 1 for true; KindString: nodeFlagVerbatim when slab[off-1:off+len+1] holds wire `"..."`
	_    uint16 // alignment padding
	off  uint32 // slab byte offset (String/Number) or start index (Array/Object)
	len  uint32 // byte length (String/Number) or child count (Array/Object)
}

// docMember is 12 bytes and completely pointer-free.
// Bit 31 of keyLen (memberKeyClean) marks a verbatim key whose surrounding
// quotes and trailing colon (`"key":`) reside at slab[keyOff-1 : keyOff+len+2].
type docMember struct {
	keyOff uint32
	keyLen uint32
	val    NodeID
}

const (
	nodeFlagVerbatim uint8  = 1
	memberKeyClean   uint32 = 1 << 31
	memberKeyLenMask uint32 = memberKeyClean - 1
)

const (
	maxPooledSlabCap    = 256 << 10
	maxPooledNodesCap   = 16384
	maxPooledMembersCap = 16384
	maxPooledElemsCap   = 32768
	maxPooledStackCap   = 1024
	maxSlabSize         = math.MaxUint32
)

var (
	errDocumentTooLarge = errors.New("ujson: document exceeds 4 GiB arena limit")
	errInvalidNode      = errors.New("ujson: invalid node ID in document")
	errNilDoc           = errors.New("ujson: nil *Doc")
)

// Doc is a pooled, pointer-free dynamic JSON document tree for workloads whose
// schema is unknown at compile time (API gateways, payload transformation,
// auditing, and dynamic array/object manipulation).
//
// Every decoded object key, string value, and number literal is copied into
// Doc's own contiguous byte slab during unmarshaling; Doc never retains views
// into the HTTP request buffer.
//
// Doc implements encoding/json.Unmarshaler and encoding/json.Marshaler (as well
// as Go 1.27's encoding/json/v2.UnmarshalerFrom and MarshalerTo), so it passes
// directly to [Read] and [Write]. A Doc is not safe for concurrent mutation by
// multiple goroutines.
type Doc struct {
	nodes   []docNode
	members []docMember
	elems   []NodeID
	slab    []byte
	root    NodeID
	hasRoot bool

	// Reusable scratch stacks used during non-recursive parsing so steady-state
	// decoding performs zero heap allocations.
	stackFrames []parseFrame
	scratchIDs  []NodeID
	scratchMems []docMember
}

type parseFrame struct {
	nodeIdx   NodeID
	startPos  int  // start index in scratchIDs (array) or scratchMems (object)
	isObject  bool // false: array, true: object
	afterItem bool // false right after '{'/'['; true after at least one member/element
}

var docPool plocal.Cache[*Doc]

func init() {
	docPool.Init(func() *Doc {
		return &Doc{
			nodes:       make([]docNode, 0, 256),
			members:     make([]docMember, 0, 256),
			elems:       make([]NodeID, 0, 256),
			slab:        make([]byte, 0, 8<<10),
			stackFrames: make([]parseFrame, 0, 32),
			scratchIDs:  make([]NodeID, 0, 256),
			scratchMems: make([]docMember, 0, 256),
			root:        InvalidNode,
		}
	})
}

// Acquire returns an empty [Doc] from the pool. Call [Release] when finished.
// A zero-value &Doc{} is also ready to use without calling Acquire.
func Acquire() *Doc {
	d := docPool.Get()
	d.Reset()
	return d
}

// Release resets d and returns it to the pool if its backing slices are within
// the pooled size bounds (oversized documents are left to GC so a transient
// multi-megabyte payload never pins memory permanently). The caller must not
// touch d or any string/slice obtained from d after Release.
func Release(d *Doc) {
	if d == nil {
		return
	}
	if cap(d.slab) > maxPooledSlabCap ||
		cap(d.nodes) > maxPooledNodesCap ||
		cap(d.members) > maxPooledMembersCap ||
		cap(d.elems) > maxPooledElemsCap ||
		cap(d.stackFrames) > maxPooledStackCap ||
		cap(d.scratchIDs) > maxPooledElemsCap ||
		cap(d.scratchMems) > maxPooledMembersCap {
		return
	}
	d.Reset()
	docPool.Put(d)
}

// Reset clears all nodes and strings in d while keeping the underlying slice
// capacities for reuse.
func (d *Doc) Reset() {
	d.nodes = d.nodes[:0]
	d.members = d.members[:0]
	d.elems = d.elems[:0]
	d.slab = d.slab[:0]
	d.stackFrames = d.stackFrames[:0]
	d.scratchIDs = d.scratchIDs[:0]
	d.scratchMems = d.scratchMems[:0]
	d.root = InvalidNode
	d.hasRoot = false
}

// validNode performs an unsigned range check that is safe on both 32-bit and
// 64-bit architectures (where int(InvalidNode) would be -1 on 32-bit int).
func (d *Doc) validNode(id NodeID) bool {
	return uint64(id) < uint64(len(d.nodes))
}

// Root returns the root node's ID, or [InvalidNode] if d holds no JSON value.
func (d *Doc) Root() NodeID {
	if !d.hasRoot {
		return InvalidNode
	}
	return d.root
}

// Kind returns the [Kind] of node id, or KindNull if id is out of range.
func (d *Doc) Kind(id NodeID) Kind {
	if !d.validNode(id) {
		return KindNull
	}
	return d.nodes[id].kind
}

// Bool returns the boolean value of a KindBool node (false for other kinds).
func (d *Doc) Bool(id NodeID) bool {
	if !d.validNode(id) || d.nodes[id].kind != KindBool {
		return false
	}
	return d.nodes[id].bval != 0
}

// String returns the unescaped UTF-8 string value of a KindString node. The
// returned string is backed by d's owned byte slab and stays valid until d is
// reset or released.
func (d *Doc) String(id NodeID) string {
	if !d.validNode(id) || d.nodes[id].kind != KindString {
		return ""
	}
	n := d.nodes[id]
	return d.slabString(n.off, n.len)
}

// RawNumber returns the exact JSON number literal of a KindNumber node (for
// example "482913077" or "3.25e-07"). The returned string is backed by d's
// owned byte slab and stays valid until d is reset or released.
func (d *Doc) RawNumber(id NodeID) string {
	if !d.validNode(id) || d.nodes[id].kind != KindNumber {
		return ""
	}
	n := d.nodes[id]
	return d.slabString(n.off, n.len)
}

// ArrayElems returns the contiguous slice of child NodeIDs for a KindArray
// node. Reordering elements in place (reversing, rotating, sorting) mutates
// the array order in d with zero allocations. Reslicing to change length is
// not reflected unless confined to the returned slice's elements.
func (d *Doc) ArrayElems(id NodeID) []NodeID {
	if !d.validNode(id) || d.nodes[id].kind != KindArray {
		return nil
	}
	n := d.nodes[id]
	if n.len == 0 {
		return nil
	}
	return d.elems[n.off : n.off+n.len : n.off+n.len]
}

// ObjectLen reports the number of members in a KindObject node.
func (d *Doc) ObjectLen(id NodeID) int {
	if !d.validNode(id) || d.nodes[id].kind != KindObject {
		return 0
	}
	return int(d.nodes[id].len)
}

// ObjectMembers yields every member of a KindObject node in document order.
func (d *Doc) ObjectMembers(id NodeID) iter.Seq[Member] {
	return func(yield func(Member) bool) {
		if !d.validNode(id) || d.nodes[id].kind != KindObject {
			return
		}
		n := d.nodes[id]
		end := n.off + n.len
		for i := n.off; i < end; i++ {
			m := d.members[i]
			if !yield(Member{
				Key:   d.slabString(m.keyOff, m.keyLen&memberKeyLenMask),
				Value: m.val,
			}) {
				return
			}
		}
	}
}

// WalkArrays invokes fn once for every KindArray node in d (at every nesting
// depth, including the root if it is an array), passing that array's mutable
// child slice so the caller can reorder elements in place in O(nodes) time
// without recursion.
func (d *Doc) WalkArrays(fn func(elems []NodeID)) {
	if !d.hasRoot || fn == nil {
		return
	}
	nodes := d.nodes
	elems := d.elems
	for i := range nodes {
		if nodes[i].kind != KindArray {
			continue
		}
		off := nodes[i].off
		ln := nodes[i].len
		if ln == 0 {
			fn(nil)
			continue
		}
		fn(elems[off : off+ln : off+ln])
	}
}

func (d *Doc) slabString(off, ln uint32) string {
	if ln == 0 {
		return ""
	}
	b := d.slab[off : off+ln]
	return unsafe.String(unsafe.SliceData(b), len(b))
}

func (d *Doc) addNode(n docNode) (NodeID, error) {
	if uint64(len(d.nodes)) >= uint64(InvalidNode) {
		return InvalidNode, errDocumentTooLarge
	}
	id := NodeID(len(d.nodes))
	d.nodes = append(d.nodes, n)
	return id, nil
}

// docEnc binds Doc's backing slices onto the stack during serialization so
// recursive calls do not reload slice headers through *Doc after appending to dst.
type docEnc struct {
	nodes   []docNode
	members []docMember
	elems   []NodeID
	slab    []byte
}

func writeDocToBuffer(buf *bytes.Buffer, doc *Doc) error {
	need := 8
	if doc != nil && doc.hasRoot {
		need = max(len(doc.slab)+len(doc.nodes)*2+16, 64)
	}
	buf.Grow(need)
	out, err := doc.appendJSON(buf.AvailableBuffer())
	if err != nil {
		return err
	}
	_, _ = buf.Write(out)
	return nil
}

// appendJSON serializes d as compact RFC 8259 JSON onto dst with bounds and
// depth guards (protecting against corrupted or cyclic NodeIDs if a caller
// mutates ArrayElems with invalid handles).
func (d *Doc) appendJSON(dst []byte) ([]byte, error) {
	if d == nil || !d.hasRoot {
		return append(dst, "null"...), nil
	}
	enc := docEnc{
		nodes:   d.nodes,
		members: d.members,
		elems:   d.elems,
		slab:    d.slab,
	}
	return enc.appendNode(dst, d.root, 0)
}

func (e *docEnc) appendNode(dst []byte, id NodeID, depth int) ([]byte, error) {
	if uint64(id) >= uint64(len(e.nodes)) {
		return dst, errInvalidNode
	}
	n := e.nodes[id]
	switch n.kind {
	case KindNull:
		return append(dst, "null"...), nil
	case KindBool:
		if n.bval != 0 {
			return append(dst, "true"...), nil
		}
		return append(dst, "false"...), nil
	case KindNumber:
		return append(dst, e.slab[n.off:n.off+n.len]...), nil
	case KindString:
		if n.len == 0 {
			return append(dst, `""`...), nil
		}
		if n.bval != 0 {
			return append(dst, e.slab[n.off-1:n.off+n.len+1]...), nil
		}
		return appendQuotedJSONString(dst, e.slab[n.off:n.off+n.len]), nil
	case KindArray:
		nextDepth := depth + 1
		if nextDepth > maxNestingDepth {
			return dst, ErrTooDeep
		}
		dst = append(dst, '[')
		nodes := e.nodes
		slab := e.slab
		elems := e.elems[n.off : n.off+n.len]
		var err error
		for i, childID := range elems {
			if i > 0 {
				dst = append(dst, ',')
			}
			if uint64(childID) >= uint64(len(nodes)) {
				return dst, errInvalidNode
			}
			cn := nodes[childID]
			switch cn.kind {
			case KindNumber:
				dst = append(dst, slab[cn.off:cn.off+cn.len]...)
			case KindString:
				if cn.bval != 0 {
					dst = append(dst, slab[cn.off-1:cn.off+cn.len+1]...)
					continue
				}
				dst, err = e.appendNode(dst, childID, nextDepth)
			case KindBool:
				if cn.bval != 0 {
					dst = append(dst, "true"...)
				} else {
					dst = append(dst, "false"...)
				}
			case KindNull:
				dst = append(dst, "null"...)
			default:
				dst, err = e.appendNode(dst, childID, nextDepth)
			}
			if err != nil {
				return dst, err
			}
		}
		return append(dst, ']'), nil
	case KindObject:
		nextDepth := depth + 1
		if nextDepth > maxNestingDepth {
			return dst, ErrTooDeep
		}
		dst = append(dst, '{')
		nodes := e.nodes
		slab := e.slab
		mems := e.members[n.off : n.off+n.len]
		var err error
		for i := range mems {
			if i > 0 {
				dst = append(dst, ',')
			}
			m := mems[i]
			kLen := m.keyLen & memberKeyLenMask
			if kLen == 0 {
				dst = append(dst, `"":`...)
			} else if m.keyLen&memberKeyClean != 0 {
				dst = append(dst, slab[m.keyOff-1:m.keyOff+kLen+2]...)
			} else {
				dst = appendQuotedJSONString(dst, slab[m.keyOff:m.keyOff+kLen])
				dst = append(dst, ':')
			}
			childID := m.val
			if uint64(childID) >= uint64(len(nodes)) {
				return dst, errInvalidNode
			}
			cn := nodes[childID]
			switch cn.kind {
			case KindNumber:
				dst = append(dst, slab[cn.off:cn.off+cn.len]...)
			case KindString:
				if cn.bval != 0 {
					dst = append(dst, slab[cn.off-1:cn.off+cn.len+1]...)
					continue
				}
				dst, err = e.appendNode(dst, childID, nextDepth)
			case KindBool:
				if cn.bval != 0 {
					dst = append(dst, "true"...)
				} else {
					dst = append(dst, "false"...)
				}
			case KindNull:
				dst = append(dst, "null"...)
			default:
				dst, err = e.appendNode(dst, childID, nextDepth)
			}
			if err != nil {
				return dst, err
			}
		}
		return append(dst, '}'), nil
	default:
		// 防御性回退，无真实场景：内部仅构造 KindNull..KindObject 节点。
		return dst, errInvalidNode
	}
}

const hexDigits = "0123456789abcdef"

// appendQuotedJSONString writes a valid UTF-8 byte slice as a RFC 8259 JSON
// string onto dst without escaping `<`, `>`, `&` unnecessarily, escaping only
// `"`, `\`, and control bytes < 0x20. Uses 8-byte SWAR + TZCNT to jump directly
// past clean printable ASCII spans before copying.
func appendQuotedJSONString(dst, s []byte) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		for i+8 <= len(s) {
			w := binary.LittleEndian.Uint64(s[i:])
			x := w ^ 0x2222222222222222 // '"'
			y := w ^ 0x5c5c5c5c5c5c5c5c // '\\'
			mask := (w | (w - 0x2020202020202020) | (x - 0x0101010101010101) | (y - 0x0101010101010101)) & 0x8080808080808080
			if mask != 0 {
				i += bits.TrailingZeros64(mask) >> 3
				break
			}
			i += 8
		}
		if i >= len(s) {
			break
		}
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			i++
			continue
		}
		if i > start {
			dst = append(dst, s[start:i]...)
		}
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0x0f])
		}
		i++
		start = i
	}
	if start < len(s) {
		dst = append(dst, s[start:]...)
	}
	return append(dst, '"')
}

// MarshalJSON implements encoding/json.Marshaler on a value receiver so both
// *Doc and value Doc (including non-pointer struct fields or map values)
// serialize identically across Go 1.26 and Go 1.27+.
func (d Doc) MarshalJSON() ([]byte, error) {
	out := make([]byte, 0, max(len(d.slab)+len(d.nodes)*4, 8))
	return d.appendJSON(out)
}

// UnmarshalJSON implements encoding/json.Unmarshaler.
func (d *Doc) UnmarshalJSON(data []byte) error {
	return d.unmarshalRawBytes(data)
}
