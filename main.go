package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/joho/godotenv"
)

type uploadJob struct {
	fullPath string
	relPath  string
	key      string
}

type fileMeta struct {
	contentType  string
	cacheControl string
}

func envOr(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func metadataForFile(filePath string) fileMeta {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".woff2":
		return fileMeta{
			contentType:  "font/woff2",
			cacheControl: "public, max-age=31536000, immutable",
		}
	case ".css":
		return fileMeta{
			contentType:  "text/css; charset=utf-8",
			cacheControl: "public, max-age=86400",
		}
	case ".json":
		return fileMeta{
			contentType:  "application/json; charset=utf-8",
			cacheControl: "public, max-age=86400",
		}
	default:
		return fileMeta{
			contentType:  "application/octet-stream",
			cacheControl: "public, max-age=86400",
		}
	}
}

func isNotFoundError(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		return code == "NotFound" || code == "NoSuchKey" || code == "404"
	}
	return false
}

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func collectFiles(rootDir, prefix string) ([]uploadJob, error) {
	var jobs []uploadJob
	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(rootDir, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		key := relSlash
		if prefix != "" {
			key = prefix + "/" + relSlash
		}
		jobs = append(jobs, uploadJob{
			fullPath: path,
			relPath:  relSlash,
			key:      key,
		})
		return nil
	})
	return jobs, err
}

func main() {
	envPathFlag := flag.String("env", ".env", "Path to .env file with R2 credentials")
	dirFlag := flag.String("dir", "./dist/fonts", "Local directory of font files to upload")
	bucketFlag := flag.String("bucket", "", "Target R2 bucket (overrides R2_BUCKET/BUCKET_NAME)")
	prefixFlag := flag.String("prefix", "", "Object key prefix (overrides R2_PREFIX, default: fonts)")
	workersFlag := flag.Int("workers", 12, "Concurrent upload workers")
	dryRunFlag := flag.Bool("dry-run", false, "Check and report changes without uploading")
	forceFlag := flag.Bool("force", false, "Upload all files even if size and ETag match")
	verifyFlag := flag.Bool("verify", true, "Verify live CDN URL responds HTTP 200 after upload")
	flag.Parse()

	if err := godotenv.Load(*envPathFlag); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "Warning: failed to load %s: %v\n", *envPathFlag, err)
	}

	endpoint := strings.TrimRight(envOr("R2_ENDPOINT", "BUCKET_ENDPOINT"), "/")
	if endpoint == "" {
		if accountID := envOr("R2_ACCOUNT_ID", "CLOUDFLARE_ACCOUNT_ID"); accountID != "" {
			endpoint = "https://" + accountID + ".r2.cloudflarestorage.com"
		}
	}
	accessKey := envOr("R2_ACCESS_KEY_ID", "BUCKET_ACCESS_KEY")
	secretKey := envOr("R2_SECRET_ACCESS_KEY", "BUCKET_SECRET_KEY")
	region := envOr("R2_REGION", "BUCKET_REGION")
	if region == "" {
		region = "auto"
	}
	bucket := strings.TrimSpace(*bucketFlag)
	if bucket == "" {
		bucket = envOr("R2_BUCKET", "BUCKET_NAME")
	}
	prefix := strings.Trim(*prefixFlag, "/")
	if *prefixFlag == "" {
		prefix = strings.Trim(envOr("R2_PREFIX"), "/")
		if prefix == "" {
			prefix = "fonts"
		}
	}
	cdnBaseURL := strings.TrimRight(envOr("CDN_BASE_URL"), "/")
	if cdnBaseURL == "" {
		cdnBaseURL = "https://cdn.hivezar.com/fonts"
	}

	if endpoint == "" || accessKey == "" || secretKey == "" || bucket == "" {
		fmt.Fprintln(os.Stderr, "Missing required R2 configuration (R2_ENDPOINT, R2_ACCESS_KEY_ID, R2_SECRET_ACCESS_KEY, R2_BUCKET).")
		fmt.Fprintf(os.Stderr, "Copy .env.example to %s and fill in your credentials.\n", *envPathFlag)
		os.Exit(1)
	}

	workers := *workersFlag
	if workers < 1 {
		workers = 1
	}

	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(
		ctx,
		config.WithRegion(region),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load AWS SDK config: %v\n", err)
		os.Exit(1)
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
	})

	jobs, err := collectFiles(*dirFlag, prefix)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to scan %s: %v\n", *dirFlag, err)
		os.Exit(1)
	}

	mode := ""
	if *dryRunFlag {
		mode += " [DRY RUN]"
	}
	if *forceFlag {
		mode += " [FORCE]"
	}
	fmt.Printf("Uploading %s -> %s/%s/ (%d files, %d workers, endpoint=%s, region=%s)%s\n",
		*dirFlag, bucket, prefix, len(jobs), workers, endpoint, region, mode)

	jobCh := make(chan uploadJob, len(jobs))
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)

	var uploaded atomic.Int64
	var skipped atomic.Int64
	var failed atomic.Int64
	var errMu sync.Mutex
	var failures []string

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobCh {
				data, err := os.ReadFile(job.fullPath)
				if err != nil {
					failed.Add(1)
					errMu.Lock()
					failures = append(failures, fmt.Sprintf("%s: read error: %v", job.key, err))
					errMu.Unlock()
					continue
				}

				if !*forceFlag {
					headOut, err := client.HeadObject(ctx, &s3.HeadObjectInput{
						Bucket: aws.String(bucket),
						Key:    aws.String(job.key),
					})
					if err == nil {
						localMD5 := md5Hex(data)
						remoteLen := aws.ToInt64(headOut.ContentLength)
						remoteETag := strings.ToLower(strings.Trim(aws.ToString(headOut.ETag), `"`))
						etagMatches := remoteETag == "" || strings.Contains(remoteETag, "-") || remoteETag == localMD5
						if remoteLen == int64(len(data)) && etagMatches {
							skipped.Add(1)
							continue
						}
					} else if !isNotFoundError(err) {
						failed.Add(1)
						errMu.Lock()
						failures = append(failures, fmt.Sprintf("%s: head error: %v", job.key, err))
						errMu.Unlock()
						continue
					}
				}

				if *dryRunFlag {
					uploaded.Add(1)
					continue
				}

				meta := metadataForFile(job.fullPath)
				_, err = client.PutObject(ctx, &s3.PutObjectInput{
					Bucket:       aws.String(bucket),
					Key:          aws.String(job.key),
					Body:         bytes.NewReader(data),
					ContentType:  aws.String(meta.contentType),
					CacheControl: aws.String(meta.cacheControl),
				})
				if err != nil {
					failed.Add(1)
					errMu.Lock()
					failures = append(failures, fmt.Sprintf("%s: put error: %v", job.key, err))
					errMu.Unlock()
					continue
				}
				uploaded.Add(1)
			}
		}()
	}
	wg.Wait()

	fmt.Printf("Summary: uploaded=%d skipped=%d failed=%d total=%d\n",
		uploaded.Load(), skipped.Load(), failed.Load(), len(jobs))

	if len(failures) > 0 {
		fmt.Fprintln(os.Stderr, "Failures:")
		limit := len(failures)
		if limit > 20 {
			limit = 20
		}
		for _, f := range failures[:limit] {
			fmt.Fprintf(os.Stderr, "  - %s\n", f)
		}
		os.Exit(1)
	}

	if *verifyFlag && !*dryRunFlag {
		verifyURL := cdnBaseURL + "/jost/font.css"
		httpClient := &http.Client{Timeout: 15 * time.Second}
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, verifyURL, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "CDN verify request build failed: %v\n", err)
			os.Exit(1)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Live CDN check %s failed: %v\n", verifyURL, err)
			os.Exit(1)
		}
		resp.Body.Close()
		fmt.Printf("Live CDN check %s -> HTTP %d\n", verifyURL, resp.StatusCode)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			os.Exit(1)
		}
	}
}
