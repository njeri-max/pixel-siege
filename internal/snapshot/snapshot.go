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
	Pixels []byte
}

// Version 1 had no epoch. Old snapshots are still read, as epoch 0.
const version = 2

// Encode packs a chunk as: version, seq, epoch, checksum, gzipped pixels.
func Encode(c Chunk) []byte {
	b := bytes.NewBuffer([]byte{version})
	b.Write(binary.BigEndian.AppendUint64(nil, c.Seq))
	b.Write(binary.BigEndian.AppendUint64(nil, c.Epoch))
	b.Write(binary.BigEndian.AppendUint32(nil, checksum(b.Bytes()[1:], c.Pixels)))
	gz := gzip.NewWriter(b)
	gz.Write(c.Pixels)
	gz.Close()
	return b.Bytes()
}

// Decode unpacks a chunk of exactly size pixels.
func Decode(data []byte, size int) (Chunk, error) {
	numbers := 16 // bytes of seq and epoch
	if len(data) > 0 && data[0] == 1 {
		numbers = 8
	} else if len(data) == 0 || data[0] != version {
		return Chunk{}, ErrCorrupt
	}
	if len(data) < 1+numbers+4 {
		return Chunk{}, ErrCorrupt
	}
	header, rest := data[1:1+numbers], data[1+numbers:]
	c := Chunk{Seq: binary.BigEndian.Uint64(header)}
	if numbers == 16 {
		c.Epoch = binary.BigEndian.Uint64(header[8:])
	}
	gz, err := gzip.NewReader(bytes.NewReader(rest[4:]))
	if err != nil {
		return Chunk{}, ErrCorrupt
	}
	c.Pixels, err = io.ReadAll(io.LimitReader(gz, int64(size)+1))
	if err != nil || len(c.Pixels) != size || checksum(header, c.Pixels) != binary.BigEndian.Uint32(rest) {
		return Chunk{}, ErrCorrupt
	}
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
