package providers

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/transcribe"
	ttypes "github.com/aws/aws-sdk-go-v2/service/transcribe/types"
	"github.com/aws/smithy-go"

	"github.com/bykclk/voxrouter/internal/audio"
	"github.com/bykclk/voxrouter/internal/lang"
	"github.com/bykclk/voxrouter/internal/stt"
)

// AWSTranscribe runs AWS Transcribe batch jobs: upload to S3, start a job,
// poll until it finishes, download the transcript, then delete the job and
// the uploaded object. Credentials come from the standard AWS chain
// (environment, ~/.aws, instance role).
type AWSTranscribe struct {
	name   string
	bucket string
	prefix string
	// options narrow language identification when a request names none.
	options []string
	s3      *s3.Client
	tr      *transcribe.Client
	client  *http.Client
}

func newAWSTranscribe(ctx context.Context, name, region, bucket, prefix string, options []string, client *http.Client) (*AWSTranscribe, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, err
	}
	return &AWSTranscribe{
		name:    name,
		bucket:  bucket,
		prefix:  prefix,
		options: options,
		s3:      s3.NewFromConfig(cfg),
		tr:      transcribe.NewFromConfig(cfg),
		client:  client,
	}, nil
}

var awsMediaFormats = map[string]ttypes.MediaFormat{
	"mp3": ttypes.MediaFormatMp3, "mp4": ttypes.MediaFormatMp4, "wav": ttypes.MediaFormatWav,
	"flac": ttypes.MediaFormatFlac, "ogg": ttypes.MediaFormatOgg, "amr": ttypes.MediaFormatAmr,
	"webm": ttypes.MediaFormatWebm, "m4a": ttypes.MediaFormatM4a,
	// Ogg audio under its other names.
	"oga": ttypes.MediaFormatOgg, "opus": ttypes.MediaFormatOgg,
}

func (p *AWSTranscribe) Transcribe(ctx context.Context, a *stt.Audio, opts stt.Options) (*stt.Transcript, error) {
	job := "voxrouter-" + uuid.New().String()
	ext := audio.Ext(a.Filename)
	key := p.prefix + job
	if ext != "" {
		key += "." + ext
	}

	if _, err := p.s3.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(p.bucket),
		Key:         aws.String(key),
		Body:        bytes.NewReader(a.Data),
		ContentType: aws.String(a.MIMEType),
	}); err != nil {
		return nil, p.wrap("s3 upload", err)
	}
	defer p.cleanup(ctx, func(ctx context.Context) error {
		_, err := p.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(p.bucket), Key: aws.String(key)})
		return err
	})

	in := &transcribe.StartTranscriptionJobInput{
		TranscriptionJobName: aws.String(job),
		Media:                &ttypes.Media{MediaFileUri: aws.String("s3://" + p.bucket + "/" + key)},
	}
	if f, ok := awsMediaFormats[ext]; ok {
		in.MediaFormat = f
	}
	if loc := lang.AWSLocale(opts.Language); loc != "" {
		in.LanguageCode = ttypes.LanguageCode(loc)
	} else {
		in.IdentifyLanguage = aws.Bool(true)
		for _, o := range p.options {
			in.LanguageOptions = append(in.LanguageOptions, ttypes.LanguageCode(lang.AWSLocale(o)))
		}
	}
	if _, err := p.tr.StartTranscriptionJob(ctx, in); err != nil {
		return nil, p.wrap("start job", err)
	}
	defer p.cleanup(ctx, func(ctx context.Context) error {
		_, err := p.tr.DeleteTranscriptionJob(ctx, &transcribe.DeleteTranscriptionJobInput{TranscriptionJobName: aws.String(job)})
		return err
	})

	done, err := p.wait(ctx, job)
	if err != nil {
		return nil, err
	}
	t, err := p.fetch(ctx, aws.ToString(done.Transcript.TranscriptFileUri))
	if err != nil {
		return nil, err
	}
	t.Language = lang.Normalize(string(done.LanguageCode))
	return t, nil
}

// wait polls the job with a growing interval (1s up to 5s).
func (p *AWSTranscribe) wait(ctx context.Context, job string) (*ttypes.TranscriptionJob, error) {
	interval := time.Second
	for {
		out, err := p.tr.GetTranscriptionJob(ctx, &transcribe.GetTranscriptionJobInput{TranscriptionJobName: aws.String(job)})
		if err != nil {
			return nil, p.wrap("get job", err)
		}
		j := out.TranscriptionJob
		switch j.TranscriptionJobStatus {
		case ttypes.TranscriptionJobStatusCompleted:
			if j.Transcript == nil || j.Transcript.TranscriptFileUri == nil {
				return nil, &stt.Error{Kind: stt.KindServer, Msg: p.name + ": completed job has no transcript URI"}
			}
			return j, nil
		case ttypes.TranscriptionJobStatusFailed:
			return nil, &stt.Error{Kind: stt.KindBadRequest, Msg: p.name + ": job failed: " + aws.ToString(j.FailureReason)}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
		interval = min(interval*3/2, 5*time.Second)
	}
}

// fetch downloads the transcript JSON from the presigned URI AWS returns.
func (p *AWSTranscribe) fetch(ctx context.Context, uri string) (*stt.Transcript, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, stt.FromResponse(p.name+" transcript download", resp)
	}
	// AWS encodes times as strings ("1.23").
	var r struct {
		Results struct {
			Transcripts []struct {
				Transcript string `json:"transcript"`
			} `json:"transcripts"`
			Items []struct {
				Type         string `json:"type"`
				StartTime    string `json:"start_time"`
				EndTime      string `json:"end_time"`
				Alternatives []struct {
					Content string `json:"content"`
				} `json:"alternatives"`
			} `json:"items"`
			AudioSegments []struct {
				Transcript string `json:"transcript"`
				StartTime  string `json:"start_time"`
				EndTime    string `json:"end_time"`
			} `json:"audio_segments"`
		} `json:"results"`
	}
	if err := json.UnmarshalRead(resp.Body, &r); err != nil {
		return nil, &stt.Error{Kind: stt.KindServer, Msg: fmt.Sprintf("%s: unreadable transcript: %v", p.name, err), Err: err}
	}
	t := &stt.Transcript{}
	if len(r.Results.Transcripts) > 0 {
		t.Text = strings.TrimSpace(r.Results.Transcripts[0].Transcript)
	}
	for _, it := range r.Results.Items {
		if it.Type == "pronunciation" && len(it.Alternatives) > 0 {
			t.Words = append(t.Words, stt.Word{Start: num(it.StartTime), End: num(it.EndTime), Word: it.Alternatives[0].Content})
		}
	}
	for _, s := range r.Results.AudioSegments {
		t.Segments = append(t.Segments, stt.Segment{Start: num(s.StartTime), End: num(s.EndTime), Text: strings.TrimSpace(s.Transcript)})
	}
	return t, nil
}

// cleanup runs best-effort deletion even when ctx was cancelled.
func (p *AWSTranscribe) cleanup(ctx context.Context, f func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_ = f(ctx)
}

// wrap classifies AWS SDK errors by their error code.
func (p *AWSTranscribe) wrap(op string, err error) error {
	msg := fmt.Sprintf("%s: %s: %v", p.name, op, err)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		kind := stt.KindUnknown
		switch apiErr.ErrorCode() {
		case "ThrottlingException", "TooManyRequestsException", "LimitExceededException", "SlowDown", "RequestLimitExceeded":
			kind = stt.KindRateLimited
		case "AccessDenied", "AccessDeniedException", "UnrecognizedClientException", "InvalidAccessKeyId",
			"SignatureDoesNotMatch", "ExpiredToken", "ExpiredTokenException", "InvalidClientTokenId", "NoSuchBucket":
			kind = stt.KindAuth
		case "BadRequestException", "ValidationException", "ConflictException":
			kind = stt.KindBadRequest
		case "InternalFailureException", "InternalError", "ServiceUnavailable", "ServiceUnavailableException":
			kind = stt.KindServer
		}
		return &stt.Error{Kind: kind, Msg: msg, Err: err}
	}
	if strings.Contains(err.Error(), "credentials") {
		return &stt.Error{Kind: stt.KindAuth, Msg: msg, Err: err}
	}
	e := stt.Classify(err)
	return &stt.Error{Kind: e.Kind, Msg: msg, Err: err}
}

func num(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}
