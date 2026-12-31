// Package snapshot saves chunks to object storage so that recovery replays only
// the log written since the last save, rather than the whole war.
package snapshot

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sync"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var (
	ErrNotFound = errors.New("snapshot not found")
	ErrCorrupt  = errors.New("snapshot is corrupt")
)

// Store is the small part of object storage the game needs. Put must be atomic:
// readers see the old object or the new one, never a mixture.
type Store interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error) // ErrNotFound if absent
}

const version = 1

// Encode packs a chunk as: version, sequence number, checksum, gzipped pixels.
func Encode(seq uint64, px []byte) []byte {
	var b bytes.Buffer
	b.WriteByte(version)
	b.Write(binary.BigEndian.AppendUint64(nil, seq))
	b.Write(binary.BigEndian.AppendUint32(nil, checksum(seq, px)))
	gz := gzip.NewWriter(&b)
	gz.Write(px)
	gz.Close()
	return b.Bytes()
}

// Decode unpacks a chunk of exactly size pixels.
func Decode(data []byte, size int) (seq uint64, px []byte, err error) {
	if len(data) < 13 || data[0] != version {
		return 0, nil, ErrCorrupt
	}
	seq = binary.BigEndian.Uint64(data[1:])
	gz, err := gzip.NewReader(bytes.NewReader(data[13:]))
	if err != nil {
		return 0, nil, ErrCorrupt
	}
	px, err = io.ReadAll(io.LimitReader(gz, int64(size)+1))
	if err != nil || len(px) != size || checksum(seq, px) != binary.BigEndian.Uint32(data[9:]) {
		return 0, nil, ErrCorrupt
	}
	return seq, px, nil
}

// checksum covers the sequence number too: right pixels at the wrong log
// position would be just as harmful as wrong pixels.
func checksum(seq uint64, px []byte) uint32 {
	sum := crc32.ChecksumIEEE(binary.BigEndian.AppendUint64(nil, seq))
	return crc32.Update(sum, crc32.IEEETable, px)
}

// Memory is a Store for tests and infrastructure-free play.
type Memory struct{ m sync.Map }

func (s *Memory) Put(_ context.Context, key string, data []byte) error {
	s.m.Store(key, bytes.Clone(data))
	return nil
}

func (s *Memory) Get(_ context.Context, key string) ([]byte, error) {
	if v, ok := s.m.Load(key); ok {
		return v.([]byte), nil
	}
	return nil, ErrNotFound
}

// S3 is a Store for any S3-compatible service.
type S3 struct {
	client *minio.Client
	bucket string
}

func NewS3(endpoint, bucket, accessKey, secretKey string) (*S3, error) {
	c, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(accessKey, secretKey, "")})
	if err != nil {
		return nil, err
	}
	return &S3{client: c, bucket: bucket}, nil
}

// EnsureBucket creates the bucket if it does not exist yet.
func (s *S3) EnsureBucket(ctx context.Context) error {
	ok, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil || ok {
		return err
	}
	return s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{})
}

func (s *S3) Put(ctx context.Context, key string, data []byte) error {
	_, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/octet-stream"})
	return err
}

func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()
	data, err := io.ReadAll(obj)
	if err != nil {
		if minio.ToErrorResponse(err).Code == "NoSuchKey" {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("reading %s: %w", key, err)
	}
	return data, nil
}
