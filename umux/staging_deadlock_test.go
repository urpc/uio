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

package umux_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urpc/uio"
	"github.com/urpc/uio/blockio"
	"github.com/urpc/uio/umux"
	"github.com/urpc/uio/utls"
)

func selfSignedTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	srv := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: priv}}}
	cli := &tls.Config{InsecureSkipVerify: true}
	return srv, cli
}

type metaEchoHandler struct {
	metaBytes atomic.Int64
}

func (*metaEchoHandler) OnOpen(uio.Conn) {}
func (h *metaEchoHandler) OnMetadata(_ uio.Conn, meta []byte) {
	h.metaBytes.Add(int64(len(meta)))
}
func (*metaEchoHandler) OnRead(c uio.Conn) error {
	for {
		chunk := c.PeekChunk()
		if len(chunk) == 0 {
			if c.State()&uio.StateReadEnded != 0 {
				_ = c.CloseWrite()
			}
			return nil
		}
		if _, err := c.Write(chunk); err != nil {
			return err
		}
		_, _ = c.Discard(len(chunk))
	}
}
func (*metaEchoHandler) OnTimer(uio.Conn) error  { return nil }
func (*metaEchoHandler) OnClose(uio.Conn, error) {}

// TestUmuxOverUTLSTightStagingBoundAndMaxFrame verifies that umux frames whose
// wire size (header + payload, or SYN metadata) exceeds utls's StagingBound
// (e.g. default 64 KiB StagingBound vs MaxFrame=64 KiB -> 65548B, or tight 8 KiB
// StagingBound vs 32 KiB/64 KiB frames and 48 KiB SYN metadata) never deadlock.
func TestUmuxOverUTLSTightStagingBoundAndMaxFrame(t *testing.T) {
	srvTLS, cliTLS := selfSignedTLS(t)

	cases := []struct {
		name         string
		stagingBound int
		maxFrame     int
		metaSize     int
		payloadSizes []int
	}{
		{
			name:         "default_64k_staging_with_64k_maxframe",
			stagingBound: 0, // utls DefaultStagingBound = 64 KiB (< 64 KiB + 12B frame!)
			maxFrame:     64 << 10,
			metaSize:     64 << 10,
			payloadSizes: []int{65536, 98304, 196608},
		},
		{
			name:         "tight_8k_staging_with_32k_maxframe",
			stagingBound: 8 << 10,
			maxFrame:     32 << 10,
			metaSize:     48 << 10,
			payloadSizes: []int{8193, 32768, 65537, 131072},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := &metaEchoHandler{}
			srv := umux.NewServer(umux.Config{
				Handler:     handler,
				MaxFrame:    tc.maxFrame,
				MaxMetadata: 64 << 10,
				WindowSize:  256 << 10,
			})
			ln, err := srv.Listen("tcp://127.0.0.1:0", uio.WithLayers(
				utls.ServerLayer(utls.LayerOptions{
					TLSConfig:    srvTLS,
					StagingBound: tc.stagingBound,
				}),
			))
			if err != nil {
				t.Fatalf("Listen: %v", err)
			}
			t.Cleanup(func() {
				_ = srv.Close(nil)
				_ = srv.Wait()
			})

			cli := umux.NewClient(umux.Config{
				Handler:     &blockio.Handler{},
				MaxFrame:    tc.maxFrame,
				MaxMetadata: 64 << 10,
				WindowSize:  256 << 10,
			})
			t.Cleanup(func() {
				_ = cli.Close(nil)
				_ = cli.Wait()
			})

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			sess, err := cli.Dial(ctx, "tcp://"+ln.Addr().String(), uio.WithLayers(
				utls.ClientLayer(utls.LayerOptions{
					TLSConfig:    cliTLS.Clone(),
					StagingBound: tc.stagingBound,
				}),
			))
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			t.Cleanup(func() { _ = sess.Close(nil) })

			meta := bytes.Repeat([]byte("M"), tc.metaSize)
			var wg sync.WaitGroup
			for i, sz := range tc.payloadSizes {
				wg.Add(1)
				go func(idx, size int) {
					defer wg.Done()
					st, err := sess.OpenWith(ctx, meta)
					if err != nil {
						t.Errorf("stream %d OpenWith: %v", idx, err)
						return
					}
					bc, err := blockio.Wrap(st)
					if err != nil {
						_ = st.Close()
						t.Errorf("stream %d blockio.Wrap: %v", idx, err)
						return
					}
					defer bc.Close()
					_ = bc.SetDeadline(time.Now().Add(8 * time.Second))

					payload := bytes.Repeat([]byte{byte(idx*17 + 1)}, size)
					writeErr := make(chan error, 1)
					go func() {
						_, werr := bc.Write(payload)
						if werr == nil {
							werr = st.CloseWrite()
						}
						writeErr <- werr
					}()
					got, rerr := io.ReadAll(bc)
					werr := <-writeErr
					if werr != nil || rerr != nil {
						t.Errorf("stream %d (sz=%d) werr=%v rerr=%v", idx, size, werr, rerr)
						return
					}
					if !bytes.Equal(got, payload) {
						t.Errorf("stream %d (sz=%d) echo mismatch: got %d bytes", idx, size, len(got))
					}
				}(i, sz)
			}
			wg.Wait()

			wantMeta := int64(len(tc.payloadSizes) * tc.metaSize)
			if got := handler.metaBytes.Load(); got != wantMeta {
				t.Fatalf("received metadata bytes = %d, want %d", got, wantMeta)
			}
		})
	}
}
