package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlyTOmeLight/artifact-go/sdk/go/storagev1"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

type attachmentTestTransport func(*http.Request) (*http.Response, error)

func (f attachmentTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestArtifactAttachmentAccess(t *testing.T) {
	const publicOrigin = "https://s3.example.test"
	png := []byte("\x89PNG\r\n\x1a\nimage bytes")
	for _, tc := range []struct {
		name, mode, kind, mediaType, wantDelivery  string
		allowPublic, internal, badMagic, badLength bool
		sizeOverride                               int64
		configTTL, grantTTL, leaseTTL, deadlineTTL time.Duration
		maxTTL                                     int64
		wantErr                                    error
	}{
		{name: "presign configured ttl", allowPublic: true, configTTL: 45 * time.Second, maxTTL: 45, wantDelivery: "url"},
		{name: "presign default ttl", allowPublic: true, maxTTL: 300, wantDelivery: "url"},
		{name: "presign grant ttl minus margin", allowPublic: true, grantTTL: 53 * time.Second, maxTTL: 43, wantDelivery: "url"},
		{name: "presign lease ttl", allowPublic: true, leaseTTL: 37 * time.Second, maxTTL: 37, wantDelivery: "url"},
		{name: "presign deadline ttl", allowPublic: true, deadlineTTL: 29 * time.Second, maxTTL: 29, wantDelivery: "url"},
		{name: "presign rejects near expiry", allowPublic: true, leaseTTL: 9 * time.Second, wantErr: agent.ErrUnavailable},
		{name: "presign rejects invalid magic", allowPublic: true, badMagic: true, wantErr: agent.ErrInvalid},
		{name: "presign rejects changed object size", allowPublic: true, badLength: true, wantErr: agent.ErrInvalid},
		{name: "presign rejects oversized object", allowPublic: true, sizeOverride: 21 << 20, wantErr: agent.ErrInvalid},
		{name: "internal inline with allowlist", allowPublic: true, internal: true, wantDelivery: "inline"},
		{name: "empty allowlist inline", wantDelivery: "inline"},
		{name: "explicit inline", allowPublic: true, mode: "inline", wantDelivery: "inline"},
		{name: "document inline", allowPublic: true, kind: "document", mediaType: "application/pdf", wantDelivery: "inline"},
		{name: "inline rejects wrong content length", internal: true, badLength: true, wantErr: agent.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := png
			if tc.badMagic {
				data = bytes.Repeat([]byte{'x'}, len(data))
			}
			if tc.mediaType == "application/pdf" {
				data = []byte("%PDF-1.7\nexample")
			}
			frozenSize := int64(len(data))
			if tc.badLength {
				frozenSize++
			}
			now := time.Now()
			grantTTL := tc.grantTTL
			if grantTTL == 0 {
				grantTTL = time.Hour
			}
			leaseTTL := tc.leaseTTL
			if leaseTTL == 0 {
				leaseTTL = 10 * time.Minute
			}
			deadlineTTL := tc.deadlineTTL
			if deadlineTTL == 0 {
				deadlineTTL = time.Hour
			}
			endpoint := publicOrigin
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/storage/grants":
					var grant storagev1.CreateGrantRequest
					if err := json.NewDecoder(r.Body).Decode(&grant); err != nil ||
						!slices.Equal(grant.FileIDs, []string{"file-1"}) ||
						grant.Scope.Preset != "download" || grant.TTLSeconds != nil {
						t.Errorf("invalid download grant request: %+v, %v", grant, err)
					}
					for name, want := range map[string]string{
						"Authorization":                   "Bearer service-key",
						"X-Impersonate-Target-Tenant-Id":  "tenant",
						"X-Impersonate-Target-Project-Id": "project",
						"X-Impersonate-Target-User-Id":    "owner",
						"X-Resource-User-Id":              "owner",
					} {
						if got := r.Header.Get(name); got != want {
							t.Errorf("%s = %q, want %q", name, got, want)
						}
					}
					if tc.internal {
						endpoint = server.URL
					}
					_ = json.NewEncoder(w).Encode(storagev1.GrantResponse{
						Endpoint:       endpoint,
						Region:         "us-east-1",
						ForcePathStyle: true,
						ExpiresAt:      now.Add(grantTTL),
						Credentials: storagev1.GrantCredentials{
							AccessKeyID:     "temporary-access-key",
							SecretAccessKey: "temporary-secret",
							SessionToken:    "temporary-token",
						},
						Files: []storagev1.GrantFile{
							{FileID: "file-1", Bucket: "bucket", ObjectKey: "object"},
						},
					})
				case "/bucket/object":
					ranged := tc.allowPublic && !tc.internal && tc.mode != "inline" &&
						tc.kind != "document"
					if ranged != (r.Header.Get("Range") == "bytes=0-511") {
						t.Errorf("unexpected range: %q", r.Header.Get("Range"))
					}
					w.Header().Set("Content-Length", strconv.Itoa(len(data)))
					if ranged {
						size := int64(len(data))
						if tc.sizeOverride > 0 {
							size = tc.sizeOverride
						}
						w.Header().
							Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, size))
						w.WriteHeader(http.StatusPartialContent)
					}
					_, _ = w.Write(data)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			store, err := NewArtifact(server.URL, "service-key", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			adapter := store.(*artifactClient)
			local, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			adapter.httpClient.Transport = attachmentTestTransport(
				func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "s3.example.test" {
						r = r.Clone(r.Context())
						r.URL.Scheme, r.URL.Host = local.Scheme, local.Host
					}
					return http.DefaultTransport.RoundTrip(r)
				},
			)
			origins := []string{}
			if tc.allowPublic {
				origins = append(origins, publicOrigin)
			}
			kind, mediaType := tc.kind, tc.mediaType
			if kind == "" {
				kind, mediaType = "image", "image/png"
			}
			project := "project"
			req := AttachmentAccessRequest{
				Attachment: execution.Attachment{
					ID:        "file-1",
					Kind:      execution.AttachmentKind(kind),
					MediaType: mediaType,
					SizeBytes: frozenSize,
				},
				Mode:                   tc.mode,
				Now:                    now,
				CheckedAt:              now,
				LeaseUntil:             now.Add(leaseTTL),
				Deadline:               now.Add(deadlineTTL),
				PresignTTL:             tc.configTTL,
				PresignedPublicOrigins: origins,
			}
			result, err := store.AccessAttachment(t.Context(), Identity{
				TenantID: "tenant", ProjectID: &project, PropagatedUserID: "owner",
			}, req)
			defer result.Release()
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("access error = %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				if result.Delivery != "" || strings.Contains(err.Error(), "temporary-") {
					t.Fatal("upstream credentials or a partial result escaped")
				}
				return
			}
			if result.Delivery != tc.wantDelivery {
				t.Fatalf("delivery = %q, want %q", result.Delivery, tc.wantDelivery)
			}
			if result.Delivery == "inline" {
				if !bytes.Equal(result.Data, data) || result.URL != "" ||
					result.ExpiresAt != (time.Time{}) {
					t.Fatal("invalid inline response")
				}
				if attachmentInlineBudget.TryAcquire(attachmentInlineBudgetBytes) {
					attachmentInlineBudget.Release(attachmentInlineBudgetBytes)
					t.Fatal("inline byte reservation released before consumption")
				}
				result.Release()
				if !attachmentInlineBudget.TryAcquire(attachmentInlineBudgetBytes) {
					t.Fatal("inline byte reservation not freed")
				}
				attachmentInlineBudget.Release(attachmentInlineBudgetBytes)
				return
			}
			signed, err := url.Parse(result.URL)
			if err != nil || signed.Host != "s3.example.test" || signed.Scheme != "https" ||
				result.Data != nil {
				t.Fatal("invalid presigned response")
			}
			query := signed.Query()
			seconds, err := strconv.ParseInt(query.Get("X-Amz-Expires"), 10, 64)
			if err != nil || seconds > tc.maxTTL || seconds < tc.maxTTL-2 ||
				query.Get("X-Amz-Signature") == "" || result.ExpiresAt.IsZero() ||
				strings.Contains(result.URL, "temporary-secret") {
				t.Fatalf("presigned response TTL = %d, want up to %d", seconds, tc.maxTTL)
			}
		})
	}
}

func TestAttachmentInlineBudgetBlocksBeforeFetching(t *testing.T) {
	if !attachmentInlineBudget.TryAcquire(attachmentInlineBudgetBytes) {
		t.Fatal("byte budget unavailable at start of test")
	}
	defer attachmentInlineBudget.Release(attachmentInlineBudgetBytes)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	// With no budget, the read must stop before touching its S3 client.
	if result, err := readAttachmentInline(
		ctx,
		nil,
		nil,
		1024,
	); !errors.Is(err, agent.ErrUnavailable) ||
		result.Data != nil {
		t.Fatalf("budget exhaustion did not reject inline read: %v", err)
	}
}

func makeFTYP(major string, compat ...string) []byte {
	size := uint32(16 + 4*len(compat))
	buf := make([]byte, size)
	binary.BigEndian.PutUint32(buf[0:4], size)
	copy(buf[4:8], "ftyp")
	copy(buf[8:12], major)
	for i, brand := range compat {
		copy(buf[16+4*i:20+4*i], brand)
	}
	return buf
}

func TestMP4HeaderValidationRejectsAVIFAndHEIC(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		want bool
	}{
		{name: "standard mp4 isom/mp41", data: append(makeFTYP("isom", "isom", "iso2", "avc1", "mp41"), []byte("mdat")...), want: true},
		{name: "minimal mp42", data: makeFTYP("mp42"), want: true},
		{name: "M4V video", data: makeFTYP("M4V ", "M4V ", "isom"), want: true},
		{name: "avif with isom compatible", data: makeFTYP("avif", "avif", "mif1", "miaf", "isom"), want: false},
		{name: "avis image sequence", data: makeFTYP("avis", "avif", "msf1", "mp41"), want: false},
		{name: "heic with isom compatible", data: makeFTYP("heic", "mif1", "heic", "isom"), want: false},
		{name: "heix", data: makeFTYP("heix", "isom"), want: false},
		{name: "hevc image brand", data: makeFTYP("mif1", "hevc", "mp41"), want: false},
		{name: "msf1", data: makeFTYP("msf1", "mp42"), want: false},
		{name: "ffmpeg audio-only M4A with isom/iso2", data: makeFTYP("M4A ", "M4A ", "isom", "iso2"), want: false},
		{name: "ffmpeg audio-only M4A with iso6", data: makeFTYP("M4A ", "iso6", "isom"), want: false},
		{name: "audiobook M4B", data: makeFTYP("M4B ", "isom", "mp42"), want: false},
		{name: "protected audio M4P", data: makeFTYP("M4P ", "isom"), want: false},
		{name: "quicktime only", data: makeFTYP("qt  ", "qt  "), want: false},
		{name: "too short", data: []byte("\x00\x00\x00\x0cftypmp42"), want: false},
		{name: "misaligned box size", data: func() []byte {
			b := makeFTYP("mp42", "isom")
			binary.BigEndian.PutUint32(b[0:4], 18)
			return b
		}(), want: false},
		{name: "box size exceeds buffer", data: func() []byte {
			b := makeFTYP("mp42")
			binary.BigEndian.PutUint32(b[0:4], 64)
			return b
		}(), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesAttachmentHeader(tc.data, "video/mp4"); got != tc.want {
				t.Fatalf("matchesAttachmentHeader(%s) = %t, want %t", tc.name, got, tc.want)
			}
		})
	}
}

type countingErrorBody struct {
	remaining int64
	readBytes *atomic.Int64
	closed    *atomic.Bool
	failAfter int64
	failErr   error
}

func (b *countingErrorBody) Read(p []byte) (int, error) {
	if b.failErr != nil && b.readBytes.Load() >= b.failAfter {
		return 0, b.failErr
	}
	if b.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > b.remaining {
		n = b.remaining
	}
	if b.failErr != nil && b.readBytes.Load()+n > b.failAfter {
		n = b.failAfter - b.readBytes.Load()
		if n <= 0 {
			return 0, b.failErr
		}
	}
	for i := range n {
		p[i] = 'X'
	}
	b.remaining -= n
	b.readBytes.Add(n)
	return int(n), nil
}

func (b *countingErrorBody) Close() error {
	b.closed.Store(true)
	return nil
}

func TestAttachmentBoundedS3ErrorAndNetworkErrors(t *testing.T) {
	const publicOrigin = "https://s3.example.test"
	png := []byte("\x89PNG\r\n\x1a\nimage bytes")
	now := time.Now()
	grantJSON, err := json.Marshal(storagev1.GrantResponse{
		Endpoint:       publicOrigin,
		Region:         "us-east-1",
		ForcePathStyle: true,
		ExpiresAt:      now.Add(time.Hour),
		Credentials: storagev1.GrantCredentials{
			AccessKeyID:     "ak",
			SecretAccessKey: "sk",
			SessionToken:    "tok",
		},
		Files: []storagev1.GrantFile{{FileID: "file-1", Bucket: "bucket", ObjectKey: "object"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	project := "project"
	identity := Identity{TenantID: "tenant", ProjectID: &project, PropagatedUserID: "owner"}

	t.Run("huge 500 error body is bounded to 64 KiB", func(t *testing.T) {
		var readBytes atomic.Int64
		var closed atomic.Bool
		store, err := NewArtifact("http://artifact.local", "service-key", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		store.(*artifactClient).httpClient.Transport = attachmentTestTransport(
			func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/storage/grants" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(grantJSON)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": {"application/xml"}},
					Body: &countingErrorBody{
						remaining: 2 << 20,
						readBytes: &readBytes,
						closed:    &closed,
					},
				}, nil
			},
		)
		_, err = store.AccessAttachment(t.Context(), identity, AttachmentAccessRequest{
			Attachment: execution.Attachment{
				ID:        "file-1",
				Kind:      execution.AttachmentImage,
				MediaType: "image/png",
				SizeBytes: int64(len(png)),
			},
			Mode:       "inline",
			Now:        now,
			CheckedAt:  now,
			LeaseUntil: now.Add(time.Minute),
			Deadline:   now.Add(2 * time.Minute),
		})
		if !errors.Is(err, agent.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if readBytes.Load() > maxS3ErrorBodyBytes || !closed.Load() {
			t.Fatalf(
				"error body read=%d (limit=%d), closed=%t",
				readBytes.Load(),
				maxS3ErrorBodyBytes,
				closed.Load(),
			)
		}
	})

	t.Run("huge 307 redirect body is bounded to 64 KiB", func(t *testing.T) {
		var readBytes atomic.Int64
		var closed atomic.Bool
		store, err := NewArtifact("http://artifact.local", "service-key", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		store.(*artifactClient).httpClient.Transport = attachmentTestTransport(
			func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/storage/grants" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(grantJSON)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusTemporaryRedirect,
					Header: http.Header{
						"Content-Type": {"application/xml"},
						"Location":     {"https://other.example.test/object"},
					},
					Body: &countingErrorBody{
						remaining: 2 << 20,
						readBytes: &readBytes,
						closed:    &closed,
					},
				}, nil
			},
		)
		_, err = store.AccessAttachment(t.Context(), identity, AttachmentAccessRequest{
			Attachment: execution.Attachment{
				ID:        "file-1",
				Kind:      execution.AttachmentImage,
				MediaType: "image/png",
				SizeBytes: int64(len(png)),
			},
			Mode:       "inline",
			Now:        now,
			CheckedAt:  now,
			LeaseUntil: now.Add(time.Minute),
			Deadline:   now.Add(2 * time.Minute),
		})
		if !errors.Is(err, agent.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if readBytes.Load() > maxS3ErrorBodyBytes || !closed.Load() {
			t.Fatalf(
				"307 body read=%d (limit=%d), closed=%t",
				readBytes.Load(),
				maxS3ErrorBodyBytes,
				closed.Load(),
			)
		}
	})

	t.Run("range 500 error body is bounded to 4 KiB", func(t *testing.T) {
		var readBytes atomic.Int64
		var closed atomic.Bool
		store, err := NewArtifact("http://artifact.local", "service-key", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		store.(*artifactClient).httpClient.Transport = attachmentTestTransport(
			func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/storage/grants" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(grantJSON)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": {"application/xml"}},
					Body: &countingErrorBody{
						remaining: 2 << 20,
						readBytes: &readBytes,
						closed:    &closed,
					},
				}, nil
			},
		)
		_, err = store.AccessAttachment(t.Context(), identity, AttachmentAccessRequest{
			Attachment: execution.Attachment{
				ID:        "file-1",
				Kind:      execution.AttachmentImage,
				MediaType: "image/png",
				SizeBytes: int64(len(png)),
			},
			Mode:                   "auto",
			Now:                    now,
			CheckedAt:              now,
			LeaseUntil:             now.Add(time.Minute),
			Deadline:               now.Add(2 * time.Minute),
			PresignedPublicOrigins: []string{publicOrigin},
		})
		if !errors.Is(err, agent.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if readBytes.Load() > maxS3RangeProbeBodyBytes || !closed.Load() {
			t.Fatalf(
				"range 500 body read=%d (limit=%d), closed=%t",
				readBytes.Load(),
				maxS3RangeProbeBodyBytes,
				closed.Load(),
			)
		}
	})

	t.Run("mid-stream network reset maps to ErrUnavailable not ErrInvalid", func(t *testing.T) {
		for _, mode := range []string{"inline", "auto"} {
			t.Run(mode, func(t *testing.T) {
				var readBytes atomic.Int64
				var closed atomic.Bool
				store, err := NewArtifact("http://artifact.local", "service-key", time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				store.(*artifactClient).httpClient.Transport = attachmentTestTransport(
					func(r *http.Request) (*http.Response, error) {
						if r.URL.Path == "/v1/storage/grants" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header: http.Header{
									"Content-Type": {"application/json"},
								},
								Body: io.NopCloser(bytes.NewReader(grantJSON)),
							}, nil
						}
						hdr := http.Header{"Content-Length": {strconv.Itoa(len(png))}}
						status := http.StatusOK
						if r.Header.Get("Range") != "" {
							status = http.StatusPartialContent
							hdr.Set(
								"Content-Range",
								fmt.Sprintf("bytes 0-%d/%d", len(png)-1, len(png)),
							)
						}
						return &http.Response{
							StatusCode:    status,
							ContentLength: int64(len(png)),
							Header:        hdr,
							Body: &countingErrorBody{
								remaining: int64(len(png)),
								readBytes: &readBytes,
								closed:    &closed,
								failAfter: 4,
								failErr:   io.ErrUnexpectedEOF,
							},
						}, nil
					},
				)
				_, err = store.AccessAttachment(t.Context(), identity, AttachmentAccessRequest{
					Attachment: execution.Attachment{
						ID:        "file-1",
						Kind:      execution.AttachmentImage,
						MediaType: "image/png",
						SizeBytes: int64(len(png)),
					},
					Mode:                   mode,
					Now:                    now,
					CheckedAt:              now,
					LeaseUntil:             now.Add(time.Minute),
					Deadline:               now.Add(2 * time.Minute),
					PresignedPublicOrigins: []string{publicOrigin},
				})
				if !errors.Is(err, agent.ErrUnavailable) {
					t.Fatalf("mode=%s err = %v, want ErrUnavailable", mode, err)
				}
			})
		}
	})

	t.Run("virtual-hosted bucket falls back to inline unless bucket origin allowlisted", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			origins      []string
			wantDelivery string
			wantHost     string
		}{
			{name: "endpoint origin only falls back to inline", origins: []string{publicOrigin}, wantDelivery: "inline"},
			{name: "exact bucket origin presigns", origins: []string{"https://bucket.s3.example.test"}, wantDelivery: "url", wantHost: "bucket.s3.example.test"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				vhGrant, err := json.Marshal(storagev1.GrantResponse{
					Endpoint:       publicOrigin,
					Region:         "us-east-1",
					ForcePathStyle: false,
					ExpiresAt:      now.Add(time.Hour),
					Credentials: storagev1.GrantCredentials{
						AccessKeyID:     "ak",
						SecretAccessKey: "sk",
						SessionToken:    "tok",
					},
					Files: []storagev1.GrantFile{
						{FileID: "file-1", Bucket: "bucket", ObjectKey: "object"},
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				store, err := NewArtifact("http://artifact.local", "service-key", time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				store.(*artifactClient).httpClient.Transport = attachmentTestTransport(
					func(r *http.Request) (*http.Response, error) {
						if r.URL.Path == "/v1/storage/grants" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header: http.Header{
									"Content-Type": {"application/json"},
								},
								Body: io.NopCloser(bytes.NewReader(vhGrant)),
							}, nil
						}
						if r.URL.Host != "bucket.s3.example.test" || r.URL.Path != "/object" {
							t.Errorf("unexpected virtual-hosted S3 request: %s", r.URL)
						}
						hdr := http.Header{"Content-Length": {strconv.Itoa(len(png))}}
						status := http.StatusOK
						if r.Header.Get("Range") != "" {
							status = http.StatusPartialContent
							hdr.Set(
								"Content-Range",
								fmt.Sprintf("bytes 0-%d/%d", len(png)-1, len(png)),
							)
						}
						return &http.Response{
							StatusCode:    status,
							ContentLength: int64(len(png)),
							Header:        hdr,
							Body:          io.NopCloser(bytes.NewReader(png)),
						}, nil
					},
				)
				res, err := store.AccessAttachment(t.Context(), identity, AttachmentAccessRequest{
					Attachment: execution.Attachment{
						ID:        "file-1",
						Kind:      execution.AttachmentImage,
						MediaType: "image/png",
						SizeBytes: int64(len(png)),
					},
					Now:                    now,
					CheckedAt:              now,
					LeaseUntil:             now.Add(time.Minute),
					Deadline:               now.Add(2 * time.Minute),
					PresignedPublicOrigins: tc.origins,
				})
				defer res.Release()
				if err != nil || res.Delivery != tc.wantDelivery {
					t.Fatalf("result = %+v, err = %v, want delivery %q", res, err, tc.wantDelivery)
				}
				if tc.wantDelivery == "inline" && !bytes.Equal(res.Data, png) {
					t.Fatalf("inline bytes mismatch")
				}
				if tc.wantDelivery == "url" {
					u, parseErr := url.Parse(res.URL)
					if parseErr != nil || u.Host != tc.wantHost {
						t.Fatalf("signed URL = %q, want host %q", res.URL, tc.wantHost)
					}
				}
			})
		}
	})

	t.Run("clock skew where API is slower than DB rejects expired presign", func(t *testing.T) {
		dbNow := time.Now().Add(40 * time.Second)
		skewGrant, err := json.Marshal(storagev1.GrantResponse{
			Endpoint:       publicOrigin,
			Region:         "us-east-1",
			ForcePathStyle: true,
			ExpiresAt:      dbNow.Add(time.Hour),
			Credentials: storagev1.GrantCredentials{
				AccessKeyID:     "ak",
				SecretAccessKey: "sk",
				SessionToken:    "tok",
			},
			Files: []storagev1.GrantFile{{FileID: "file-1", Bucket: "bucket", ObjectKey: "object"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		store, err := NewArtifact("http://artifact.local", "service-key", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		store.(*artifactClient).httpClient.Transport = attachmentTestTransport(
			func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/storage/grants" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(bytes.NewReader(skewGrant)),
					}, nil
				}
				return &http.Response{
					StatusCode:    http.StatusPartialContent,
					ContentLength: int64(len(png)),
					Header: http.Header{
						"Content-Length": {strconv.Itoa(len(png))},
						"Content-Range":  {fmt.Sprintf("bytes 0-%d/%d", len(png)-1, len(png))},
					},
					Body: io.NopCloser(bytes.NewReader(png)),
				}, nil
			},
		)
		// Lease has 30s left in DB time, but local clock is 40s behind DB so signedAt+30s is already past dbNow.
		_, err = store.AccessAttachment(t.Context(), identity, AttachmentAccessRequest{
			Attachment: execution.Attachment{
				ID:        "file-1",
				Kind:      execution.AttachmentImage,
				MediaType: "image/png",
				SizeBytes: int64(len(png)),
			},
			Now:                    dbNow,
			CheckedAt:              time.Now(),
			LeaseUntil:             dbNow.Add(30 * time.Second),
			Deadline:               dbNow.Add(2 * time.Minute),
			PresignedPublicOrigins: []string{publicOrigin},
		})
		if !errors.Is(err, agent.ErrUnavailable) {
			t.Fatalf("clock-skew presign err = %v, want ErrUnavailable", err)
		}
	})
}
