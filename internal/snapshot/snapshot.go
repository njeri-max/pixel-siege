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

// Chunk is what a snapshot holds.
type Chunk struct {
	Seq    uint64 // how much of the log it includes
	Epoch  uint64 // the newest claim on the chunk up to that point
	Extra  []byte // whatever else the log says about the chunk, such as shields
	Pixels []byte
}

// Old versions are still read: 1 had no epoch and 2 had nothing extra.
const (
	version  = 3
	maxExtra = 32 << 20
)

// Encode packs a chunk as: version, seq, epoch, length of extra, checksum, and
// then extra and pixels, gzipped together.
func Encode(c Chunk) []byte {
	b := []byte{version}
	b = binary.BigEndian.AppendUint64(b, c.Seq)
	b = binary.BigEndian.AppendUint64(b, c.Epoch)
	b = binary.BigEndian.AppendUint32(b, uint32(len(c.Extra)))
	body := append(bytes.Clone(c.Extra), c.Pixels...)
	b = binary.BigEndian.AppendUint32(b, checksum(b[1:], body))
	buf := bytes.NewBuffer(b)
	gz := gzip.NewWriter(buf)
	gz.Write(body)
	gz.Close()
	return buf.Bytes()
}

// Decode unpacks a chunk of exactly size pixels.
func Decode(data []byte, size int) (Chunk, error) {
	if len(data) == 0 || data[0] < 1 || data[0] > version {
		return Chunk{}, ErrCorrupt
	}
	numbers := []int{8, 16, 20}[data[0]-1] // bytes before the checksum
	if len(data) < 1+numbers+4 {
		return Chunk{}, ErrCorrupt
	}
	header, rest := data[1:1+numbers], data[1+numbers:]
	c := Chunk{Seq: binary.BigEndian.Uint64(header)}
	extra := 0
	if data[0] >= 2 {
		c.Epoch = binary.BigEndian.Uint64(header[8:])
	}
	if data[0] >= 3 {
		if extra = int(binary.BigEndian.Uint32(header[16:])); extra > maxExtra {
			return Chunk{}, ErrCorrupt
		}
	}
	gz, err := gzip.NewReader(bytes.NewReader(rest[4:]))
	if err != nil {
		return Chunk{}, ErrCorrupt
	}
	body, err := io.ReadAll(io.LimitReader(gz, int64(extra+size)+1))
	if err != nil || len(body) != extra+size || checksum(header, body) != binary.BigEndian.Uint32(rest) {
		return Chunk{}, ErrCorrupt
	}
	c.Extra, c.Pixels = body[:extra], body[extra:]
	return c, nil
}

// checksum covers the numbers too: right pixels at the wrong log position would
// be just as harmful as wrong pixels.
func checksum(header, px []byte) uint32 {
	return crc32.Update(crc32.ChecksumIEEE(header), crc32.IEEETable, px)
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
	err = s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{})
	if minio.ToErrorResponse(err).Code == "BucketAlreadyOwnedByYou" {
		return nil // another node was just ahead of us
	}
	return err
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
