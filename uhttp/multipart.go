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

package uhttp

import (
	"errors"
	"io"
	"iter"
	"math"
	"mime"
	"mime/multipart"
	"net/textproto"
	"net/url"
)

// Multipart streaming errors.
var (
	ErrNotMultipart    = errors.New("uhttp: request Content-Type isn't multipart/form-data")
	ErrMissingBoundary = errors.New("uhttp: no multipart boundary param in Content-Type")
	ErrTooManyFields   = errors.New("uhttp: too many multipart form fields")
	ErrFieldTooLarge   = errors.New("uhttp: multipart form field too large")
	ErrTooManyFiles    = errors.New("uhttp: too many multipart files")
	ErrFileTooLarge    = errors.New("uhttp: multipart file too large")
)

const (
	defaultMaxMultipartFieldBytes = 64 << 10
	defaultMaxMultipartFields     = 128
	maxMultipartEpilogueDrain     = 64 << 10
)

// MultipartLimits bounds a streaming multipart/form-data consumption.
//
// Zero values apply safe defaults to non-file parts (64 KiB per field, 128
// non-file parts including unnamed parts) and impose no extra cap on total
// body size, single file size, or file count beyond the transport's own
// Options.MaxBodyBytes. Negative values explicitly disable the corresponding
// limit.
type MultipartLimits struct {
	MaxBodyBytes  int64 // total multipart wire body cap; <= 0 disables extra cap
	MaxFileBytes  int64 // single file part cap; <= 0 disables per-file cap
	MaxFiles      int   // max file parts; <= 0 disables file count cap
	MaxFieldBytes int64 // single non-file part cap (name + value); 0 uses 64 KiB, < 0 disables
	MaxFields     int   // max non-file parts (including unnamed); 0 uses 128, < 0 disables
}

type resolvedMultipartLimits struct {
	maxBodyBytes  int64
	maxFileBytes  int64
	maxFiles      int
	maxFieldBytes int64
	maxFields     int
}

func (l MultipartLimits) resolve() resolvedMultipartLimits {
	r := resolvedMultipartLimits{
		maxBodyBytes:  l.MaxBodyBytes,
		maxFileBytes:  l.MaxFileBytes,
		maxFiles:      l.MaxFiles,
		maxFieldBytes: l.MaxFieldBytes,
		maxFields:     l.MaxFields,
	}
	if r.maxFieldBytes == 0 {
		r.maxFieldBytes = defaultMaxMultipartFieldBytes
	} else if r.maxFieldBytes < 0 {
		r.maxFieldBytes = 0
	}
	if r.maxFields == 0 {
		r.maxFields = defaultMaxMultipartFields
	} else if r.maxFields < 0 {
		r.maxFields = 0
	}
	if r.maxBodyBytes < 0 {
		r.maxBodyBytes = 0
	}
	if r.maxFileBytes < 0 {
		r.maxFileBytes = 0
	}
	if r.maxFiles < 0 {
		r.maxFiles = 0
	}
	return r
}

// FilePart is a single file part yielded by MultipartStream.Files.
// It streams directly from the underlying multipart reader with zero disk
// buffering and is valid only for the duration of the loop iteration that
// received it; do not retain it past that iteration.
type FilePart struct {
	FormName    string               // form field name (Content-Disposition name)
	FileName    string               // client-supplied filename (untrusted; sanitize before use)
	ContentType string               // part Content-Type header, if present
	Header      textproto.MIMEHeader // raw MIME headers of this part
	Index       int                  // 0-based file index in this multipart stream

	part        *multipart.Part
	maxBytes    int64
	bodyLimiter *multipartBodyLimiter
	readBytes   int64
	eof         bool
	exceeded    bool
	closed      bool
}

// Read reads file payload bytes directly from the multipart stream.
// It returns ErrFileTooLarge if the file exceeds MultipartLimits.MaxFileBytes,
// or ErrBodyTooLarge if the stream exceeds MultipartLimits.MaxBodyBytes.
func (f *FilePart) Read(p []byte) (int, error) {
	if f.closed {
		return 0, io.ErrClosedPipe
	}
	if f.exceeded {
		return 0, ErrFileTooLarge
	}
	if f.bodyLimiter != nil && f.bodyLimiter.exceeded {
		return 0, ErrBodyTooLarge
	}
	if f.eof {
		return 0, io.EOF
	}
	if f.maxBytes > 0 {
		remain := f.maxBytes - f.readBytes
		if int64(len(p))-1 > remain {
			p = p[:remain+1]
		}
	}
	n, err := f.part.Read(p)
	if f.bodyLimiter != nil && f.bodyLimiter.exceeded {
		return 0, ErrBodyTooLarge
	}
	f.readBytes += int64(n)
	if f.maxBytes > 0 && f.readBytes > f.maxBytes {
		f.exceeded = true
		over := int(f.readBytes - f.maxBytes)
		if over <= n {
			n -= over
		}
		f.readBytes = f.maxBytes
		return n, ErrFileTooLarge
	}
	if err == io.EOF {
		f.eof = true
	}
	return n, err
}

// BytesRead reports how many payload bytes have been read from this file part.
func (f *FilePart) BytesRead() int64 { return f.readBytes }

// MultipartStream consumes a multipart/form-data (or multipart/mixed) body in
// a single streaming pass without buffering files to memory or temporary disk.
// Non-file parts with a Content-Disposition name are collected incrementally
// into Fields under MultipartLimits, while parts with a filename are yielded
// lazily by Files. Unnamed non-file parts (such as anonymous multipart/mixed
// parts) are skipped while still counted against MaxFields and MaxFieldBytes.
//
// MultipartStream is not safe for concurrent use; consume Files and inspect
// Fields from the single handler goroutine.
type MultipartStream struct {
	mr          *multipart.Reader
	rawBody     io.Reader
	bodyLimiter *multipartBodyLimiter
	limits      resolvedMultipartLimits
	fields      url.Values
	started     bool
	fileCount   int
	fieldCount  int
}

// NewMultipartStream validates contentType and constructs a lazy streaming
// multipart consumer over body. No bytes are read from body until Files is
// iterated. It works with any io.Reader (both uhttp.Request.Body and standard
// net/http.Request.Body).
func NewMultipartStream(contentType string, body io.Reader, limits MultipartLimits) (*MultipartStream, error) {
	if contentType == "" {
		return nil, ErrNotMultipart
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, ErrNotMultipart
	}
	if mediaType != "multipart/form-data" && mediaType != "multipart/mixed" {
		return nil, ErrNotMultipart
	}
	boundary := params["boundary"]
	if boundary == "" {
		return nil, ErrMissingBoundary
	}
	if body == nil {
		body = noBody
	}
	resolved := limits.resolve()
	var limiter *multipartBodyLimiter
	if resolved.maxBodyBytes > 0 {
		limiter = &multipartBodyLimiter{r: body, limit: resolved.maxBodyBytes}
		body = limiter
	}
	return &MultipartStream{
		mr:          multipart.NewReader(body, boundary),
		rawBody:     body,
		bodyLimiter: limiter,
		limits:      resolved,
		fields:      make(url.Values),
	}, nil
}

// Fields returns the non-file form fields collected so far. Inside a Files
// iteration it contains every named text field that appeared before the
// current file; after Files completes without error it contains every named
// text field in the form, including trailing fields after the last file.
// Do not read or mutate the returned map concurrently with Files.
func (s *MultipartStream) Fields() url.Values {
	return s.fields
}

// Files returns a single-pass iterator over the file parts in the multipart
// stream. Non-file parts encountered before, between, and after files are
// consumed under MultipartLimits and named text fields are added to Fields.
//
// Each yielded *FilePart is valid only for its loop iteration. Continuing to
// the next iteration drains any unread remainder of the current file under
// MaxFileBytes/MaxBodyBytes; an early break, return, panic, or limit error
// stops immediately without draining unread network bytes from the wire.
//
// If an error occurs — including while reading trailing text fields, draining
// a skipped file, or validating the closing boundary — Files yields (nil, err)
// and stops.
func (s *MultipartStream) Files() iter.Seq2[*FilePart, error] {
	return func(yield func(*FilePart, error) bool) {
		if s.started {
			yield(nil, ErrUnsupported)
			return
		}
		s.started = true

		for {
			if s.bodyLimiter != nil && s.bodyLimiter.exceeded {
				yield(nil, ErrBodyTooLarge)
				return
			}
			part, err := s.mr.NextPart()
			// Exact err == io.EOF matches mime/multipart.Reader.ReadForm and
			// rejects wrapped EOFs produced on empty, garbage, or missing-"--"
			// inputs (note: stdlib textproto still returns bare io.EOF if
			// truncated directly inside a part's MIME header block).
			if err == io.EOF {
				if s.bodyLimiter != nil && s.bodyLimiter.exceeded {
					yield(nil, ErrBodyTooLarge)
					return
				}
				if derr := s.drainEpilogue(); derr != nil {
					yield(nil, derr)
				}
				return
			}
			if err != nil {
				if s.bodyLimiter != nil && s.bodyLimiter.exceeded {
					err = ErrBodyTooLarge
				}
				yield(nil, err)
				return
			}
			// multipart.Reader prefetches up to 4 KiB into its bufio.Reader: if
			// prefetch crossed MaxBodyBytes while parsing this part's headers,
			// fail now rather than yielding a doomed FilePart.
			if s.bodyLimiter != nil && s.bodyLimiter.exceeded {
				yield(nil, ErrBodyTooLarge)
				return
			}

			if part.FileName() == "" {
				if err := s.readField(part); err != nil {
					yield(nil, err)
					return
				}
				continue
			}

			if s.limits.maxFiles > 0 && s.fileCount >= s.limits.maxFiles {
				yield(nil, ErrTooManyFiles)
				return
			}

			fp := &FilePart{
				FormName:    part.FormName(),
				FileName:    part.FileName(),
				ContentType: part.Header.Get("Content-Type"),
				Header:      part.Header,
				Index:       s.fileCount,
				part:        part,
				maxBytes:    s.limits.maxFileBytes,
				bodyLimiter: s.bodyLimiter,
			}
			s.fileCount++

			var keepGoing bool
			func() {
				defer func() {
					if !keepGoing {
						fp.closed = true
					}
				}()
				keepGoing = yield(fp, nil)
			}()
			if !keepGoing {
				return
			}

			// Caller is advancing to the next part: drain any unread remainder
			// of fp through fp itself so MaxFileBytes and MaxBodyBytes still
			// hold even when a file is skipped with continue.
			var drainErr error
			if !fp.eof {
				_, drainErr = io.Copy(io.Discard, fp)
			}
			fp.closed = true
			if drainErr != nil {
				yield(nil, drainErr)
				return
			}
		}
	}
}

func (s *MultipartStream) readField(part *multipart.Part) error {
	if s.limits.maxFields > 0 && s.fieldCount >= s.limits.maxFields {
		return ErrTooManyFields
	}
	s.fieldCount++

	name := part.FormName()
	if s.limits.maxFieldBytes > 0 && int64(len(name)) > s.limits.maxFieldBytes {
		return ErrFieldTooLarge
	}

	var valueLimit int64
	if s.limits.maxFieldBytes > 0 {
		valueLimit = s.limits.maxFieldBytes - int64(len(name))
	}

	var r io.Reader = part
	if s.limits.maxFieldBytes > 0 && valueLimit < math.MaxInt64 {
		r = io.LimitReader(part, valueLimit+1)
	}
	if name == "" {
		// Unnamed non-file part: discard bounded by maxFieldBytes without retaining.
		n, err := io.Copy(io.Discard, r)
		if s.bodyLimiter != nil && s.bodyLimiter.exceeded {
			return ErrBodyTooLarge
		}
		if err != nil {
			return err
		}
		if s.limits.maxFieldBytes > 0 && n > valueLimit {
			return ErrFieldTooLarge
		}
		return nil
	}

	data, err := io.ReadAll(r)
	if s.bodyLimiter != nil && s.bodyLimiter.exceeded {
		return ErrBodyTooLarge
	}
	if err != nil {
		return err
	}
	if s.limits.maxFieldBytes > 0 && int64(len(data)) > valueLimit {
		return ErrFieldTooLarge
	}
	s.fields.Add(name, string(data))
	return nil
}

// drainEpilogue reads any trailing chunked terminator or small RFC 2046
// epilogue after the closing "--boundary--" so uhttp's streamed Request.Body
// observes io.EOF and keeps HTTP/1.1 keep-alive open. Epilogues exceeding
// maxMultipartEpilogueDrain (64 KiB) return ErrBodyTooLarge rather than being
// silently left unread.
func (s *MultipartStream) drainEpilogue() error {
	if s.rawBody == nil {
		return nil
	}
	_, err := io.CopyN(io.Discard, s.rawBody, maxMultipartEpilogueDrain+1)
	if s.bodyLimiter != nil && s.bodyLimiter.exceeded {
		return ErrBodyTooLarge
	}
	if err == io.EOF {
		return nil
	}
	if err == nil {
		return ErrBodyTooLarge
	}
	return err
}

type multipartBodyLimiter struct {
	r        io.Reader
	limit    int64
	read     int64
	exceeded bool
}

func (l *multipartBodyLimiter) Read(p []byte) (int, error) {
	if l.exceeded {
		return 0, ErrBodyTooLarge
	}
	remain := l.limit - l.read
	if int64(len(p))-1 > remain {
		p = p[:remain+1]
	}
	n, err := l.r.Read(p)
	l.read += int64(n)
	if l.read > l.limit {
		l.exceeded = true
		over := int(l.read - l.limit)
		if over <= n {
			n -= over
		}
		return n, ErrBodyTooLarge
	}
	return n, err
}
