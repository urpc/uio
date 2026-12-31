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
	"encoding"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"math/bits"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
)

var errUnsupportedFloat = errors.New("ujson: unsupported NaN or Inf float value")

var (
	jsonMarshalerType = reflect.TypeFor[json.Marshaler]()
	textMarshalerType = reflect.TypeFor[encoding.TextMarshaler]()
	textAppenderType  = reflect.TypeFor[encoding.TextAppender]()
	jsonNumberType    = reflect.TypeFor[json.Number]()
	timeDurationType  = reflect.TypeFor[time.Duration]()

	typeEncoderCache sync.Map // map[reflect.Type]*cachedTypePlan
)

// rawSliceHeader matches Go's runtime slice representation with a GC-safe
// unsafe.Pointer data field.
type rawSliceHeader struct {
	Data unsafe.Pointer
	Len  int
	Cap  int
}

type opKind uint8

const (
	opBool opKind = iota
	opInt
	opInt8
	opInt16
	opInt32
	opInt64
	opUint
	opUint8
	opUint16
	opUint32
	opUint64
	opUintptr
	opFloat32
	opFloat64
	opString
	opStringSlice
	opIntSlice
	opInt64Slice
	opSlice
	opPtr
)

type structOp struct {
	prefix   string
	offset   uintptr
	relDepth int
	kind     opKind
	elemSize uintptr
	plan     *typePlan
}

type typePlan struct {
	isStruct       bool
	maxStaticDepth int
	estSize        int
	elemSize       uintptr
	closing        string
	ops            []structOp
	elem           *typePlan
	primKind       opKind
}

type cachedTypePlan struct {
	plan *typePlan // nil means fall back to standard library encoder
}

type planProgress struct {
	plan  *typePlan
	epoch int // incremented each time a JSON container (Struct or Slice) is entered
}

// tryFastMarshalToBuffer serializes common pointer-to-struct and slice values
// directly into buf using a cached per-type field plan without invoking a
// per-field token encoder state machine. Returns handled=false for types with
// custom marshalers, maps, interfaces, conditional struct tags, or other forms
// delegated to the standard library.
func tryFastMarshalToBuffer(buf *bytes.Buffer, v any) (bool, error) {
	if v == nil {
		_, _ = buf.WriteString("null")
		return true, nil
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer:
		t := rv.Type().Elem()
		if t.Kind() != reflect.Struct {
			return false, nil
		}
		plan := lookupOrCompileTypePlan(t)
		if plan == nil {
			return false, nil
		}
		ptr := rv.UnsafePointer()
		if ptr == nil {
			_, _ = buf.WriteString("null")
			return true, nil
		}
		buf.Grow(plan.estSize)
		out, err := plan.encodeStruct(buf.AvailableBuffer(), ptr, 0)
		runtime.KeepAlive(v)
		if err != nil {
			return true, err
		}
		_, _ = buf.Write(out)
		return true, nil

	case reflect.Slice:
		t := rv.Type()
		if t.Elem().Kind() == reflect.Uint8 {
			return false, nil
		}
		plan := lookupOrCompileTypePlan(t)
		if plan == nil {
			return false, nil
		}
		if rv.IsNil() {
			out := appendNilSliceJSON(buf.AvailableBuffer())
			_, _ = buf.Write(out)
			return true, nil
		}
		n := rv.Len()
		if n == 0 {
			_, _ = buf.WriteString("[]")
			return true, nil
		}
		ptr := rv.UnsafePointer()
		const maxPreallocBytes = 1 << 20
		grow := maxPreallocBytes
		if elemEst := max(plan.elem.estSize, 1); n < (maxPreallocBytes-2)/elemEst {
			grow = 2 + n*elemEst
		}
		buf.Grow(grow)
		out, err := encodeSliceData(buf.AvailableBuffer(), ptr, n, plan.elemSize, plan.elem, 0)
		runtime.KeepAlive(v)
		if err != nil {
			return true, err
		}
		_, _ = buf.Write(out)
		return true, nil
	}
	return false, nil
}

func lookupOrCompileTypePlan(t reflect.Type) *typePlan {
	if got, ok := typeEncoderCache.Load(t); ok {
		return got.(*cachedTypePlan).plan
	}
	plan := compileTypePlan(t, make(map[reflect.Type]planProgress), 0)
	actual, _ := typeEncoderCache.LoadOrStore(t, &cachedTypePlan{plan: plan})
	return actual.(*cachedTypePlan).plan
}

func hasCustomMarshaler(t reflect.Type) bool {
	if t == jsonNumberType || t == timeDurationType {
		return true
	}
	pt := reflect.PointerTo(t)
	return t.Implements(jsonMarshalerType) || pt.Implements(jsonMarshalerType) ||
		t.Implements(textMarshalerType) || pt.Implements(textMarshalerType) ||
		t.Implements(textAppenderType) || pt.Implements(textAppenderType) ||
		hasCodecMarshaler(t) || hasCodecMarshaler(pt)
}

func isValidSimpleTagName(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9',
			c == '_', c == '-', c == '.', c == '$', c == '@', c == '/':
		default:
			return false
		}
	}
	return true
}

func compileTypePlan(t reflect.Type, inProgress map[reflect.Type]planProgress, epoch int) *typePlan {
	if hasCustomMarshaler(t) {
		return nil
	}
	if existing, ok := inProgress[t]; ok {
		if epoch == existing.epoch {
			// Pure pointer cycle without any intervening Struct or Slice
			// container (e.g. type SelfPtr *SelfPtr); delegate to stdlib so
			// every compiled cycle is guaranteed to advance container depth.
			return nil
		}
		return existing.plan
	}

	switch t.Kind() {
	case reflect.Bool:
		return &typePlan{primKind: opBool, estSize: 5}
	case reflect.Int:
		return &typePlan{primKind: opInt, estSize: 8}
	case reflect.Int8:
		return &typePlan{primKind: opInt8, estSize: 4}
	case reflect.Int16:
		return &typePlan{primKind: opInt16, estSize: 6}
	case reflect.Int32:
		return &typePlan{primKind: opInt32, estSize: 8}
	case reflect.Int64:
		return &typePlan{primKind: opInt64, estSize: 12}
	case reflect.Uint:
		return &typePlan{primKind: opUint, estSize: 8}
	case reflect.Uint8:
		return &typePlan{primKind: opUint8, estSize: 4}
	case reflect.Uint16:
		return &typePlan{primKind: opUint16, estSize: 6}
	case reflect.Uint32:
		return &typePlan{primKind: opUint32, estSize: 8}
	case reflect.Uint64:
		return &typePlan{primKind: opUint64, estSize: 12}
	case reflect.Uintptr:
		return &typePlan{primKind: opUintptr, estSize: 12}
	case reflect.Float32:
		return &typePlan{primKind: opFloat32, estSize: 10}
	case reflect.Float64:
		return &typePlan{primKind: opFloat64, estSize: 14}
	case reflect.String:
		return &typePlan{primKind: opString, estSize: 20}

	case reflect.Slice:
		elemType := t.Elem()
		if elemType.Kind() == reflect.Uint8 {
			return nil // []byte and named []uint8 slices delegate to stdlib
		}
		pk := opSlice
		switch elemType {
		case reflect.TypeFor[string]():
			pk = opStringSlice
		case reflect.TypeFor[int]():
			pk = opIntSlice
		case reflect.TypeFor[int64]():
			pk = opInt64Slice
		}
		p := &typePlan{
			primKind: pk,
			elemSize: elemType.Size(),
		}
		inProgress[t] = planProgress{plan: p, epoch: epoch}
		elemPlan := compileTypePlan(elemType, inProgress, epoch+1)
		delete(inProgress, t)
		if elemPlan == nil {
			return nil
		}
		p.elem = elemPlan
		p.estSize = max(elemPlan.estSize*4, 16)
		return p

	case reflect.Pointer:
		elemType := t.Elem()
		p := &typePlan{primKind: opPtr}
		inProgress[t] = planProgress{plan: p, epoch: epoch}
		elemPlan := compileTypePlan(elemType, inProgress, epoch)
		delete(inProgress, t)
		if elemPlan == nil {
			return nil
		}
		p.elem = elemPlan
		p.estSize = max(elemPlan.estSize, 8)
		return p

	case reflect.Struct:
		p := &typePlan{isStruct: true}
		inProgress[t] = planProgress{plan: p, epoch: epoch}
		ok := buildFlattenedStructPlan(t, p, inProgress, epoch+1)
		delete(inProgress, t)
		if !ok {
			return nil
		}
		return p

	default:
		return nil
	}
}

func buildFlattenedStructPlan(t reflect.Type, dstPlan *typePlan, inProgress map[reflect.Type]planProgress, epoch int) bool {
	var ops []structOp
	pendingPrefix := "{"
	maxDepth := 1
	if !appendStructFields(t, 0, 1, &maxDepth, &pendingPrefix, &ops, inProgress, epoch) {
		return false
	}
	if pendingPrefix == "{" {
		dstPlan.closing = "{}"
		dstPlan.estSize = 2
	} else {
		// pendingPrefix holds any trailing '}' closures from flattened sub-structs,
		// followed by the root struct's own closing '}'.
		dstPlan.closing = pendingPrefix + "}"
		est := len(dstPlan.closing)
		for i := range ops {
			est += len(ops[i].prefix) + 12
		}
		dstPlan.estSize = max(est, 16)
	}
	dstPlan.maxStaticDepth = maxDepth
	dstPlan.ops = ops
	return true
}

func appendStructFields(
	t reflect.Type,
	baseOffset uintptr,
	curDepth int,
	maxDepth *int,
	pendingPrefix *string,
	ops *[]structOp,
	inProgress map[reflect.Type]planProgress,
	epoch int,
) bool {
	if curDepth > *maxDepth {
		*maxDepth = curDepth
	}
	seenNames := make(map[string]struct{}, t.NumField())
	wroteField := false

	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if sf.Anonymous {
			return false // delegate embedded field promotion/shadowing to stdlib
		}
		tag, hasTag := sf.Tag.Lookup("json")
		if !sf.IsExported() {
			if hasTag && tag != "-" {
				return false // json/v2 rejects tagged unexported fields
			}
			continue
		}
		name := sf.Name
		if hasTag {
			if tag == "-" {
				continue
			}
			if strings.ContainsRune(tag, ',') {
				return false // delegate omitempty/omitzero/string/format options to stdlib
			}
			if tag != "" {
				if !isValidSimpleTagName(tag) {
					return false
				}
				name = tag
			}
		}
		if _, dup := seenNames[name]; dup {
			return false
		}
		seenNames[name] = struct{}{}

		sep := ""
		if wroteField {
			sep = ","
		}
		wroteField = true
		fieldHead := *pendingPrefix + sep + `"` + name + `":`
		*pendingPrefix = ""

		ft := sf.Type
		foff := baseOffset + sf.Offset

		// Flatten nested value structs without custom marshalers directly into
		// the parent's op list, merging `"nested":{"first":` into one prefix.
		if ft.Kind() == reflect.Struct && !hasCustomMarshaler(ft) {
			initSub := fieldHead + "{"
			subPrefix := initSub
			startOps := len(*ops)
			if !appendStructFields(ft, foff, curDepth+1, maxDepth, &subPrefix, ops, inProgress, epoch+1) {
				return false
			}
			if subPrefix == initSub && len(*ops) == startOps {
				*pendingPrefix = fieldHead + "{}"
			} else {
				*pendingPrefix = subPrefix + "}"
			}
			continue
		}

		subPlan := compileTypePlan(ft, inProgress, epoch)
		if subPlan == nil {
			return false
		}
		*ops = append(*ops, structOp{
			prefix:   fieldHead,
			offset:   foff,
			relDepth: curDepth,
			kind:     subPlan.primKind,
			elemSize: subPlan.elemSize,
			plan:     subPlan,
		})
	}
	if t.NumField() > 0 && !wroteField {
		return false // json/v2 rejects non-empty structs without serializable fields (e.g. errors.New)
	}
	return true
}

func (p *typePlan) encodeValue(dst []byte, ptr unsafe.Pointer, depth int) ([]byte, error) {
	if p.isStruct {
		return p.encodeStruct(dst, ptr, depth)
	}
	return encodeFieldValue(dst, ptr, p.primKind, p.elemSize, p.elem, depth)
}

func (p *typePlan) encodeStruct(dst []byte, base unsafe.Pointer, depth int) ([]byte, error) {
	if depth+p.maxStaticDepth > maxNestingDepth {
		return dst, ErrTooDeep
	}
	var err error
	for i := range p.ops {
		op := &p.ops[i]
		dst = append(dst, op.prefix...)
		fp := unsafe.Add(base, op.offset)
		switch op.kind {
		case opInt:
			dst = strconv.AppendInt(dst, int64(*(*int)(fp)), 10)
		case opInt64:
			dst = strconv.AppendInt(dst, *(*int64)(fp), 10)
		case opString:
			dst, err = appendStructJSONString(dst, *(*string)(fp))
			if err != nil {
				return dst, err
			}
		case opBool:
			if *(*bool)(fp) {
				dst = append(dst, "true"...)
			} else {
				dst = append(dst, "false"...)
			}
		case opFloat64:
			dst, err = appendJSONFloat(dst, *(*float64)(fp), 64)
			if err != nil {
				return dst, err
			}
		case opStringSlice:
			dst, err = appendStringSliceJSON(dst, (*rawSliceHeader)(fp), depth+op.relDepth)
			if err != nil {
				return dst, err
			}
		case opIntSlice:
			dst, err = appendIntSliceJSON(dst, (*rawSliceHeader)(fp), depth+op.relDepth)
			if err != nil {
				return dst, err
			}
		case opInt64Slice:
			dst, err = appendInt64SliceJSON(dst, (*rawSliceHeader)(fp), depth+op.relDepth)
			if err != nil {
				return dst, err
			}
		default:
			var subElem *typePlan
			if op.plan != nil {
				subElem = op.plan.elem
			}
			dst, err = encodeFieldValue(dst, fp, op.kind, op.elemSize, subElem, depth+op.relDepth)
			if err != nil {
				return dst, err
			}
		}
	}
	return append(dst, p.closing...), nil
}

func encodeFieldValue(dst []byte, fp unsafe.Pointer, kind opKind, elemSize uintptr, sub *typePlan, depth int) ([]byte, error) {
	switch kind {
	case opBool:
		if *(*bool)(fp) {
			return append(dst, "true"...), nil
		}
		return append(dst, "false"...), nil
	case opInt:
		return strconv.AppendInt(dst, int64(*(*int)(fp)), 10), nil
	case opInt8:
		return strconv.AppendInt(dst, int64(*(*int8)(fp)), 10), nil
	case opInt16:
		return strconv.AppendInt(dst, int64(*(*int16)(fp)), 10), nil
	case opInt32:
		return strconv.AppendInt(dst, int64(*(*int32)(fp)), 10), nil
	case opInt64:
		return strconv.AppendInt(dst, *(*int64)(fp), 10), nil
	case opUint:
		return strconv.AppendUint(dst, uint64(*(*uint)(fp)), 10), nil
	case opUint8:
		return strconv.AppendUint(dst, uint64(*(*uint8)(fp)), 10), nil
	case opUint16:
		return strconv.AppendUint(dst, uint64(*(*uint16)(fp)), 10), nil
	case opUint32:
		return strconv.AppendUint(dst, uint64(*(*uint32)(fp)), 10), nil
	case opUint64:
		return strconv.AppendUint(dst, *(*uint64)(fp), 10), nil
	case opUintptr:
		return strconv.AppendUint(dst, uint64(*(*uintptr)(fp)), 10), nil
	case opFloat32:
		return appendJSONFloat(dst, float64(*(*float32)(fp)), 32)
	case opFloat64:
		return appendJSONFloat(dst, *(*float64)(fp), 64)
	case opString:
		return appendStructJSONString(dst, *(*string)(fp))
	case opStringSlice:
		return appendStringSliceJSON(dst, (*rawSliceHeader)(fp), depth)
	case opIntSlice:
		return appendIntSliceJSON(dst, (*rawSliceHeader)(fp), depth)
	case opInt64Slice:
		return appendInt64SliceJSON(dst, (*rawSliceHeader)(fp), depth)
	case opSlice:
		sh := (*rawSliceHeader)(fp)
		if sh.Data == nil {
			return appendNilSliceJSON(dst), nil
		}
		if sh.Len == 0 {
			if depth+1 > maxNestingDepth {
				return dst, ErrTooDeep
			}
			return append(dst, '[', ']'), nil
		}
		return encodeSliceData(dst, sh.Data, sh.Len, elemSize, sub, depth)
	case opPtr:
		p := *(*unsafe.Pointer)(fp)
		if p == nil {
			return append(dst, "null"...), nil
		}
		return sub.encodeValue(dst, p, depth)
	default:
		// 防御性回退，无真实场景：compileTypePlan 仅生成上述 opKind。
		return dst, nil
	}
}

func encodeSliceData(dst []byte, data unsafe.Pointer, n int, elemSize uintptr, elem *typePlan, depth int) ([]byte, error) {
	nextDepth := depth + 1
	if nextDepth > maxNestingDepth {
		return dst, ErrTooDeep
	}
	dst = append(dst, '[')
	var err error
	if elem.isStruct {
		for i := 0; i < n; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = elem.encodeStruct(dst, unsafe.Add(data, uintptr(i)*elemSize), nextDepth)
			if err != nil {
				return dst, err
			}
		}
	} else {
		for i := 0; i < n; i++ {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst, err = encodeFieldValue(dst, unsafe.Add(data, uintptr(i)*elemSize), elem.primKind, elem.elemSize, elem.elem, nextDepth)
			if err != nil {
				return dst, err
			}
		}
	}
	return append(dst, ']'), nil
}

func appendStringSliceJSON(dst []byte, sh *rawSliceHeader, depth int) ([]byte, error) {
	if sh.Data == nil {
		return appendNilSliceJSON(dst), nil
	}
	if depth+1 > maxNestingDepth {
		return dst, ErrTooDeep
	}
	if sh.Len == 0 {
		return append(dst, '[', ']'), nil
	}
	s := unsafe.Slice((*string)(sh.Data), sh.Len)
	dst = append(dst, '[')
	var err error
	for i := range s {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst, err = appendStructJSONString(dst, s[i])
		if err != nil {
			return dst, err
		}
	}
	return append(dst, ']'), nil
}

func appendIntSliceJSON(dst []byte, sh *rawSliceHeader, depth int) ([]byte, error) {
	if sh.Data == nil {
		return appendNilSliceJSON(dst), nil
	}
	if depth+1 > maxNestingDepth {
		return dst, ErrTooDeep
	}
	if sh.Len == 0 {
		return append(dst, '[', ']'), nil
	}
	s := unsafe.Slice((*int)(sh.Data), sh.Len)
	dst = append(dst, '[')
	for i, v := range s {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = strconv.AppendInt(dst, int64(v), 10)
	}
	return append(dst, ']'), nil
}

func appendInt64SliceJSON(dst []byte, sh *rawSliceHeader, depth int) ([]byte, error) {
	if sh.Data == nil {
		return appendNilSliceJSON(dst), nil
	}
	if depth+1 > maxNestingDepth {
		return dst, ErrTooDeep
	}
	if sh.Len == 0 {
		return append(dst, '[', ']'), nil
	}
	s := unsafe.Slice((*int64)(sh.Data), sh.Len)
	dst = append(dst, '[')
	for i, v := range s {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = strconv.AppendInt(dst, v, 10)
	}
	return append(dst, ']'), nil
}

// appendStructJSONString quotes a Go string as RFC 8259 JSON using 8-byte
// SWAR + TZCNT for printable ASCII spans, delegating non-ASCII bytes (>= 0x80)
// to the active codec mode (strict UTF-8 validation in v2; U+FFFD replacement
// and U+2028/U+2029 escaping in v1).
func appendStructJSONString(dst []byte, s string) ([]byte, error) {
	if len(s) == 0 {
		return append(dst, '"', '"'), nil
	}
	b := unsafe.Slice(unsafe.StringData(s), len(s))
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(b); {
		for i+8 <= len(b) {
			w := binary.LittleEndian.Uint64(b[i:])
			x := w ^ 0x2222222222222222 // '"'
			y := w ^ 0x5c5c5c5c5c5c5c5c // '\\'
			mask := (w | (w - 0x2020202020202020) | (x - 0x0101010101010101) | (y - 0x0101010101010101)) & 0x8080808080808080
			if mask != 0 {
				i += bits.TrailingZeros64(mask) >> 3
				break
			}
			i += 8
		}
		if i >= len(b) {
			break
		}
		c := b[i]
		if c >= 0x80 {
			var err error
			dst, start, i, err = stepStructNonASCII(dst, s, start, i)
			if err != nil {
				return dst, err
			}
			continue
		}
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
	return append(dst, '"'), nil
}

// appendJSONFloat formats a finite float32/float64 using the exact ES6 cutoff
// rules shared by encoding/json and encoding/json/v2.
func appendJSONFloat(dst []byte, f float64, bits int) ([]byte, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return dst, errUnsupportedFloat
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 {
		if bits == 64 && (abs < 1e-6 || abs >= 1e21) || bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
			fmtByte = 'e'
		}
	}
	dst = strconv.AppendFloat(dst, f, fmtByte, -1, bits)
	if fmtByte == 'e' {
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, nil
}
