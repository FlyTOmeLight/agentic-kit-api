package mediaurl

import (
	"net/url"
	"testing"
)

func TestIsPublicHTTPS(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{raw: "https://assets.example/a.png", want: true},
		{raw: "https://cdn.example.com:8443/path/to/video.mp4?sig=1", want: true},
		{raw: "https://8.8.8.8/a.png", want: true},
		{raw: "https://[2606:4700:4700::1111]/a.png", want: true},
		{raw: "http://assets.example/a.png", want: false},
		{raw: "https://intranet/a.png", want: false},
		{raw: "https://localhost/a.png", want: false},
		{raw: "https://sub.localhost/a.png", want: false},
		{raw: "https://service.local/a.png", want: false},
		{raw: "https://pod.default.svc/a.png", want: false},
		{raw: "https://pod.default.svc.cluster.local/a.png", want: false},
		{raw: "https://router.home.arpa/a.png", want: false},
		{raw: "https://metadata.google.internal/a.png", want: false},
		{raw: "https://0.1.2.3/a.png", want: false},
		{raw: "https://127.0.0.1/a.png", want: false},
		{raw: "https://10.0.0.5/a.png", want: false},
		{raw: "https://100.64.0.1/a.png", want: false},
		{raw: "https://169.254.169.254/a.png", want: false},
		{raw: "https://240.0.0.1/a.png", want: false},
		{raw: "https://[::1]/a.png", want: false},
		{raw: "https://[::127.0.0.1]/a.png", want: false},
		{raw: "https://[::ffff:127.0.0.1]/a.png", want: false},
		{raw: "https://[64:ff9b::7f00:1]/a.png", want: false},
		{raw: "https://[2002:7f00:1::]/a.png", want: false},
		{raw: "https://2130706433/a.png", want: false},
		{raw: "https://0x7f000001/a.png", want: false},
		{raw: "https://127.1/a.png", want: false},
		{raw: "https://0177.0.0.1/a.png", want: false},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			u, err := url.Parse(tc.raw)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.raw, err)
			}
			if got := IsPublicHTTPS(u); got != tc.want {
				t.Fatalf("IsPublicHTTPS(%q) = %t, want %t", tc.raw, got, tc.want)
			}
		})
	}
}

func TestAttachmentCredentialsDetectionAndRedaction(t *testing.T) {
	for _, tc := range []struct {
		raw        string
		wantCred   bool
		wantRedact string
	}{
		{raw: "https://media.test/p.jpg?download=1", wantCred: false, wantRedact: "https://media.test/p.jpg?download=1"},
		{raw: "https://media.test/p.jpg?width=800&v=2", wantCred: false, wantRedact: "https://media.test/p.jpg?width=800&v=2"},
		{raw: "https://user:pass@media.test/p.jpg", wantCred: true, wantRedact: "https://media.test/p.jpg"},
		{raw: "https://s3.example.test/obj?X-Amz-Signature=abc&X-Amz-Expires=60", wantCred: true, wantRedact: "https://s3.example.test/obj"},
		{raw: "https://s3.example.test/obj?X-Amz-SignedHeaders=host", wantCred: true, wantRedact: "https://s3.example.test/obj"},
		{raw: "https://storage.googleapis.com/b/o?X-Goog-Signature=abc", wantCred: true, wantRedact: "https://storage.googleapis.com/b/o"},
		{raw: "https://storage.googleapis.com/b/o?GoogleAccessId=svc@proj", wantCred: true, wantRedact: "https://storage.googleapis.com/b/o"},
		{raw: "https://oss.example.test/b/o?OSSAccessKeyId=id&Signature=sig", wantCred: true, wantRedact: "https://oss.example.test/b/o"},
		{raw: "https://oss.example.test/b/o?x-oss-security-token=sts", wantCred: true, wantRedact: "https://oss.example.test/b/o"},
		{raw: "https://cos.example.test/b/o?q-signature=abc&q-ak=ak", wantCred: true, wantRedact: "https://cos.example.test/b/o"},
		{raw: "https://media.test/doc.pdf?token=secret", wantCred: true, wantRedact: "https://media.test/doc.pdf"},
		{raw: "https://media.test/doc.pdf?private_token=glpat-secret", wantCred: true, wantRedact: "https://media.test/doc.pdf"},
		{raw: "https://media.test/doc.pdf?download_token=dl-secret", wantCred: true, wantRedact: "https://media.test/doc.pdf"},
		{raw: "https://media.test/doc.pdf?access_token=abc", wantCred: true, wantRedact: "https://media.test/doc.pdf"},
		{raw: "https://media.test/doc.pdf?api_key=k", wantCred: true, wantRedact: "https://media.test/doc.pdf"},
		{raw: "https://blob.core.windows.net/c/b?sv=2022-11-02&se=2030-01-01", wantCred: true, wantRedact: "https://blob.core.windows.net/c/b"},
		{raw: "https://media.test/doc.pdf?a=1;b=2", wantCred: true, wantRedact: "https://media.test/doc.pdf"},
		{raw: "http://docs.example/spec.pdf?sig=short", wantCred: true, wantRedact: "http://docs.example/spec.pdf"},
		{raw: "artifact://tenant/files/v1/doc.pdf", wantCred: false, wantRedact: "artifact://tenant/files/v1/doc.pdf"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			u, err := url.Parse(tc.raw)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.raw, err)
			}
			if got := HasAttachmentCredentials(u); got != tc.wantCred {
				t.Fatalf("HasAttachmentCredentials(%q) = %t, want %t", tc.raw, got, tc.wantCred)
			}
			if got := RedactAttachmentCredentials(tc.raw); got != tc.wantRedact {
				t.Fatalf("RedactAttachmentCredentials(%q) = %q, want %q", tc.raw, got, tc.wantRedact)
			}
		})
	}
}
