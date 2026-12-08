package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/FlyTOmeLight/artifact-go/sdk/go/storagev1"
	"github.com/FlyTOmeLight/server-go/constants"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"golang.org/x/sync/semaphore"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/mediaurl"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

const (
	attachmentInlineBudgetBytes = 64 << 20
	maxS3ErrorBodyBytes         = 64 << 10
	maxS3RangeProbeBodyBytes    = 4 << 10
)

var attachmentInlineBudget = semaphore.NewWeighted(attachmentInlineBudgetBytes)

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

type boundedS3Transport struct {
	base http.RoundTripper
}

func (t *boundedS3Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	switch {
	case req.Header.Get("Range") != "":
		resp.Body = limitedReadCloser{
			Reader: io.LimitReader(resp.Body, maxS3RangeProbeBodyBytes),
			Closer: resp.Body,
		}
	case resp.StatusCode >= http.StatusMultipleChoices:
		resp.Body = limitedReadCloser{
			Reader: io.LimitReader(resp.Body, maxS3ErrorBodyBytes),
			Closer: resp.Body,
		}
	}
	return resp, nil
}

func (c *artifactClient) attachmentS3HTTPClient() *http.Client {
	hc := *c.httpClient
	hc.Transport = &boundedS3Transport{base: c.httpClient.Transport}
	return &hc
}

type AttachmentAccessRequest struct {
	Attachment             execution.Attachment
	Mode                   string
	CheckedAt              time.Time // Local monotonic time recorded before authorization.
	Now                    time.Time // Database time recorded during authorization.
	LeaseUntil             time.Time
	Deadline               time.Time
	PresignedPublicOrigins []string
	PresignTTL             time.Duration
}

type AttachmentAccessResult struct {
	ExpiresAt time.Time
	Delivery  string
	URL       string
	Data      []byte
	release   func()
}

// Release must be called after the inline data has been consumed.
func (r *AttachmentAccessResult) Release() {
	if r.release != nil {
		r.release()
		r.release = nil
	}
	r.Data = nil
}

func (req AttachmentAccessRequest) now() time.Time {
	local := time.Now()
	db := req.Now.Add(local.Sub(req.CheckedAt))
	if db.After(local) {
		return db
	}
	return local
}

func (c *artifactClient) AccessAttachment(
	ctx context.Context,
	identity Identity,
	req AttachmentAccessRequest,
) (AttachmentAccessResult, error) {
	var empty AttachmentAccessResult
	a := req.Attachment
	if err := validateIdentity(identity, a.ID); err != nil {
		return empty, err
	}
	if a.SizeBytes <= 0 || a.SizeBytes > contextbuilder.MaxDirectArtifactBytes ||
		(req.Mode != "" && req.Mode != "auto" && req.Mode != "inline") {
		return empty, agent.ErrInvalid
	}
	bound := req.LeaseUntil
	if req.Deadline.Before(bound) {
		bound = req.Deadline
	}
	remaining := bound.Sub(req.now())
	if remaining <= 0 {
		return empty, execution.ErrLeaseLost
	}
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	grant, err := c.requestAttachmentGrant(ctx, identity, a.ID)
	if err != nil {
		return empty, err
	}
	// Leave time for clock differences at the storage service.
	grantBound := grant.ExpiresAt.Add(-10 * time.Second)
	if grantBound.Before(bound) {
		bound = grantBound
	}
	remaining = bound.Sub(req.now())
	if remaining <= 0 {
		return empty, agent.ErrUnavailable
	}
	ctx, cancelGrant := context.WithTimeout(ctx, remaining)
	defer cancelGrant()
	s3Client := s3.New(s3.Options{
		Region:       grant.Region,
		BaseEndpoint: aws.String(grant.Endpoint),
		UsePathStyle: grant.ForcePathStyle,
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(
			grant.Credentials.AccessKeyID,
			grant.Credentials.SecretAccessKey,
			grant.Credentials.SessionToken,
		)),
		HTTPClient: c.attachmentS3HTTPClient(),
		Retryer:    aws.NopRetryer{},
	})
	file := grant.Files[0]
	object := &s3.GetObjectInput{Bucket: aws.String(file.Bucket), Key: aws.String(file.ObjectKey)}
	deliverInline := func() (AttachmentAccessResult, error) {
		result, err := readAttachmentInline(ctx, s3Client, object, a.SizeBytes)
		if err == nil && !req.now().Before(bound) {
			result.Release()
			return empty, agent.ErrUnavailable
		}
		return result, err
	}
	if req.Mode == "inline" || (a.Kind != execution.AttachmentImage && a.Kind != execution.AttachmentVideo) ||
		len(req.PresignedPublicOrigins) == 0 {
		return deliverInline()
	}
	presigner := s3.NewPresignClient(s3Client)
	// Resolve the exact final S3 URL (including virtual-hosted bucket prefix) locally before probing storage.
	probe, err := presigner.PresignGetObject(ctx, object, s3.WithPresignExpires(time.Minute))
	if err != nil {
		return empty, agent.ErrUnavailable
	}
	probeURL, err := url.Parse(probe.URL)
	if err != nil || probeURL.User != nil || probeURL.Fragment != "" {
		return empty, agent.ErrUnavailable
	}
	if !allowedAttachmentOrigin(probeURL, req.PresignedPublicOrigins) {
		return deliverInline()
	}
	if err := checkAttachmentHeader(ctx, s3Client, object, a); err != nil {
		return empty, err
	}
	ttl := req.PresignTTL
	if ttl == 0 {
		ttl = 300 * time.Second
	}
	ttl = min(ttl, bound.Sub(req.now())).Truncate(time.Second)
	if ttl < 10*time.Second {
		return empty, agent.ErrUnavailable
	}
	signed, err := presigner.PresignGetObject(ctx, object, s3.WithPresignExpires(ttl))
	if err != nil {
		return empty, agent.ErrUnavailable
	}
	u, err := url.Parse(signed.URL)
	if err != nil || u.User != nil || u.Fragment != "" {
		return empty, agent.ErrUnavailable
	}
	if !allowedAttachmentOrigin(u, req.PresignedPublicOrigins) {
		return deliverInline()
	}
	signedAt, err := time.Parse("20060102T150405Z", u.Query().Get("X-Amz-Date"))
	expires := signedAt.Add(ttl)
	if err != nil || expires.After(bound) || expires.Sub(req.now()) < 10*time.Second {
		return empty, agent.ErrUnavailable
	}
	return AttachmentAccessResult{Delivery: "url", URL: signed.URL, ExpiresAt: expires}, nil
}

func allowedAttachmentOrigin(u *url.URL, origins []string) bool {
	return mediaurl.IsPublicHTTPS(u) && slices.ContainsFunc(origins, func(origin string) bool {
		return strings.TrimSuffix(strings.ToLower(origin), ":443") == config.AttachmentPublicOrigin(u)
	})
}

func (c *artifactClient) requestAttachmentGrant(
	ctx context.Context,
	identity Identity,
	fileID string,
) (*storagev1.GrantResponse, error) {
	// Omit TTLSeconds because Artifact's STS issuer needs more than 900 seconds.
	payload, err := json.Marshal(storagev1.CreateGrantRequest{
		FileIDs: []string{fileID}, Scope: storagev1.GrantScope{Preset: "download"},
	})
	if err != nil {
		return nil, agent.ErrUnavailable
	}
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.endpoint+"/v1/storage/grants",
		bytes.NewReader(payload),
	)
	if err != nil {
		return nil, agent.ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.serviceAPIKey)
	req.Header.Set(constants.HeaderTenantID, identity.TenantID)
	req.Header.Set(constants.HeaderImpersonateTenantID, identity.TenantID)
	req.Header.Set(constants.HeaderImpersonateUserID, identity.PropagatedUserID)
	req.Header.Set("X-Resource-User-ID", identity.PropagatedUserID)
	if identity.ProjectID != nil && *identity.ProjectID != "" {
		req.Header.Set(constants.HeaderProjectID, *identity.ProjectID)
		req.Header.Set(constants.HeaderImpersonateProjectID, *identity.ProjectID)
	}
	if identity.RequestID != "" {
		req.Header.Set(constants.HeaderRequestID, identity.RequestID)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, agent.ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, mapGrantHTTPStatus(resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSkillGrantBodyBytes+1))
	var grant storagev1.GrantResponse
	if err != nil || len(body) > maxSkillGrantBodyBytes || json.Unmarshal(body, &grant) != nil ||
		len(grant.Files) != 1 || grant.Files[0].FileID != fileID ||
		grant.Files[0].Bucket == "" || grant.Files[0].ObjectKey == "" ||
		strings.TrimSpace(grant.Region) == "" || grant.ExpiresAt.IsZero() ||
		grant.Credentials.AccessKeyID == "" || grant.Credentials.SecretAccessKey == "" ||
		grant.Credentials.SessionToken == "" {
		return nil, agent.ErrUnavailable
	}
	endpoint, err := url.Parse(grant.Endpoint)
	if err != nil || endpoint.Hostname() == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") ||
		endpoint.User != nil || strings.ContainsAny(grant.Endpoint, "?#") {
		return nil, agent.ErrUnavailable
	}
	return &grant, nil
}

func readAttachmentInline(
	ctx context.Context,
	client *s3.Client,
	object *s3.GetObjectInput,
	size int64,
) (AttachmentAccessResult, error) {
	reserved := size + 1
	if err := attachmentInlineBudget.Acquire(ctx, reserved); err != nil {
		return AttachmentAccessResult{}, agent.ErrUnavailable
	}
	data, err := readAttachmentBytes(ctx, client, object, size)
	if err != nil {
		attachmentInlineBudget.Release(reserved)
		return AttachmentAccessResult{}, err
	}
	return AttachmentAccessResult{
		Delivery: "inline", Data: data, release: func() { attachmentInlineBudget.Release(reserved) },
	}, nil
}

func readAttachmentBytes(
	ctx context.Context,
	client *s3.Client,
	object *s3.GetObjectInput,
	size int64,
) ([]byte, error) {
	out, err := client.GetObject(ctx, object)
	if err != nil {
		return nil, agent.ErrUnavailable
	}
	defer out.Body.Close()
	if out.ContentLength != nil && *out.ContentLength != size {
		return nil, agent.ErrInvalid
	}
	return readExactBody(out.Body, size)
}

func readExactBody(r io.Reader, size int64) ([]byte, error) {
	data := make([]byte, size)
	var read int64
	for read < size {
		n, err := r.Read(data[read:])
		read += int64(n)
		if err == io.EOF {
			if read != size {
				return nil, agent.ErrInvalid
			}
			return data, nil
		}
		if err != nil {
			return nil, agent.ErrUnavailable
		}
	}
	var extra [1]byte
	for {
		n, err := r.Read(extra[:])
		if n > 0 {
			return nil, agent.ErrInvalid
		}
		if err == io.EOF {
			return data, nil
		}
		if err != nil {
			return nil, agent.ErrUnavailable
		}
	}
}

func checkAttachmentHeader(
	ctx context.Context,
	client *s3.Client,
	object *s3.GetObjectInput,
	a execution.Attachment,
) error {
	probe := *object
	probe.Range = aws.String("bytes=0-511")
	out, err := client.GetObject(ctx, &probe)
	if err != nil {
		return agent.ErrUnavailable
	}
	defer out.Body.Close()
	size := min(a.SizeBytes, 512)
	wantRange := fmt.Sprintf("bytes 0-%d/%d", size-1, a.SizeBytes)
	if aws.ToString(out.ContentRange) != wantRange ||
		(out.ContentLength != nil && *out.ContentLength != size) {
		return agent.ErrInvalid
	}
	data, err := readExactBody(out.Body, size)
	if err != nil {
		return err
	}
	if !matchesAttachmentHeader(data, a.MediaType) {
		return agent.ErrInvalid
	}
	return nil
}

func matchesAttachmentHeader(data []byte, mediaType string) bool {
	switch mediaType {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return http.DetectContentType(data) == mediaType
	case "video/mp4":
		return isMP4Header(data)
	default:
		return false
	}
}

func isMP4Header(data []byte) bool {
	if len(data) < 16 || !bytes.Equal(data[4:8], []byte("ftyp")) {
		return false
	}
	boxSize := binary.BigEndian.Uint32(data[0:4])
	if boxSize < 16 || boxSize%4 != 0 || int(boxSize) > len(data) {
		return false
	}
	hasMP4Brand := false
	checkBrand := func(brand string) bool {
		switch brand {
		case "avif", "avis", "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1", "miaf",
			"M4A ", "M4B ", "M4P ", "m4a ", "m4b ", "m4p ", "f4a ", "f4b ":
			return false
		case "mp41", "mp42", "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "avc1", "M4V ":
			hasMP4Brand = true
		}
		return true
	}
	if !checkBrand(string(data[8:12])) {
		return false
	}
	for off := 16; off < int(boxSize); off += 4 {
		if !checkBrand(string(data[off : off+4])) {
			return false
		}
	}
	return hasMP4Brand
}
