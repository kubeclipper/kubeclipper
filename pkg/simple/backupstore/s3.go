/*
 *
 *  * Copyright 2021 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package backupstore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func init() {
	RegisterProvider(&ObjectStore{})
}

var _ BackupStore = (*ObjectStore)(nil)

const (
	defaultBucket      = "kc-backups"
	bucketSetupTimeout = 10 * time.Second
)

type ObjectStore struct {
	Bucket          string `json:"bucket" yaml:"bucket"`
	Endpoint        string `json:"endpoint" yaml:"endpoint"`
	AccessKeyID     string `json:"accessKeyID" yaml:"accessKeyID"`
	AccessKeySecret string `json:"accessKeySecret" yaml:"accessKeySecret"`
	Region          string `json:"region" yaml:"region"`
	SSL             bool   `json:"ssl" yaml:"ssl"`
	Client          *minio.Client
}

func (receiver *ObjectStore) Type() string {
	return S3Storage
}

func (receiver *ObjectStore) Create() (BackupStore, error) {
	return receiver.CreateWithContext(context.Background())
}

func (receiver *ObjectStore) CreateWithContext(ctx context.Context) (BackupStore, error) {
	store, err := receiver.OpenForDownload()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, bucketSetupTimeout)
	defer cancel()
	exists, err := store.Client.BucketExists(ctx, store.Bucket)
	if err != nil {
		return nil, objectStoreError("check bucket", err)
	}
	if !exists {
		err = store.Client.MakeBucket(ctx, store.Bucket, minio.MakeBucketOptions{Region: store.Region})
		if err != nil {
			return nil, objectStoreError("create bucket", err)
		}
	}
	return store, nil
}

// OpenForDownload constructs a client without looking up or creating a bucket.
func (receiver *ObjectStore) OpenForDownload() (*ObjectStore, error) {
	client, err := minio.New(receiver.Endpoint, &minio.Options{
		Creds: credentials.NewStaticV4(receiver.AccessKeyID, receiver.AccessKeySecret, ""),
	})
	if err != nil {
		return nil, objectStoreError("open", err)
	}
	bucket := receiver.Bucket
	if bucket == "" {
		bucket = defaultBucket
	}
	return &ObjectStore{Bucket: bucket, Client: client}, nil
}

func (receiver *ObjectStore) Save(ctx context.Context, r io.Reader, fileName string) (err error) {
	defer func() { logProbe(ctx, "save object-store backup", err) }()
	_, err = receiver.Client.PutObject(ctx, receiver.Bucket, fileName, r, -1, minio.PutObjectOptions{})
	return objectStoreError("save", err)
}

func (receiver *ObjectStore) Delete(ctx context.Context, fileName string) (err error) {
	defer func() { logProbe(ctx, "delete object-store backup", err) }()
	err = receiver.Client.RemoveObject(ctx, receiver.Bucket, fileName, minio.RemoveObjectOptions{ForceDelete: true})
	return objectStoreError("delete", err)
}

func (receiver *ObjectStore) Download(ctx context.Context, fileName string, w io.Writer) (err error) {
	defer func() { logProbe(ctx, "download object-store backup", err) }()
	obj, err := receiver.Client.GetObject(ctx, receiver.Bucket, fileName, minio.GetObjectOptions{})
	if err != nil {
		return objectStoreError("download", err)
	}
	defer obj.Close()
	_, err = bufio.NewReader(obj).WriteTo(w)
	return objectStoreError("download", err)
}

// Object-store messages, URLs and even error codes may contain untrusted text.
// Publish only fixed categories and safe sentinel errors.
func objectStoreError(action string, err error) error {
	if err == nil {
		return nil
	}
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded, io.ErrUnexpectedEOF} {
		if errors.Is(err, sentinel) {
			return fmt.Errorf("object store %s: %w", action, sentinel)
		}
	}
	response := minio.ToErrorResponse(err)
	switch response.Code {
	case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "ExpiredToken":
		return fmt.Errorf("object store %s: access denied", action)
	case "NoSuchKey", "NoSuchBucket", "NotFound":
		return fmt.Errorf("object store %s: %w", action, fs.ErrNotExist)
	case "SlowDown", "ServiceUnavailable", "InternalError", "RequestTimeout":
		return fmt.Errorf("object store %s: service temporarily unavailable", action)
	}
	switch response.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("object store %s: access denied", action)
	case http.StatusNotFound:
		return fmt.Errorf("object store %s: %w", action, fs.ErrNotExist)
	default:
		return fmt.Errorf("object store %s: transfer failed", action)
	}
}
