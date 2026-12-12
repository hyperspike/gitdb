package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/config"
	"github.com/hyperspike/gitdb/internal/objstore"
)

// stringList is a repeatable flag.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// bucketCmd is `gitdb-admin bucket init`: object lock and the nodes' write-only policy
// (design §9.1), with the reconciler's object store credentials.
func bucketCmd(ctx context.Context, args []string, out io.Writer) error {
	if len(args) < 1 || args[0] != "init" {
		return flag.ErrHelp
	}
	fs := flag.NewFlagSet("bucket init", flag.ContinueOnError)
	var cfg objstore.Config
	fs.StringVar(&cfg.Endpoint, "endpoint", os.Getenv("GITDB_OBJECT_STORE_ENDPOINT"), "S3 endpoint; empty means AWS")
	fs.StringVar(&cfg.Region, "region", os.Getenv("GITDB_OBJECT_STORE_REGION"), "S3 region")
	fs.StringVar(&cfg.Bucket, "bucket", os.Getenv("GITDB_OBJECT_STORE_BUCKET"), "bucket")
	fs.StringVar(&cfg.AccessKey, "access-key", os.Getenv("GITDB_OBJECT_STORE_ACCESS_KEY"), "admin access key id")
	secretFile := fs.String("secret-key-file", os.Getenv("GITDB_OBJECT_STORE_SECRET_KEY_FILE"), "file holding the admin secret key")
	retention := fs.String("retention", "30d", "object lock retention (compliance mode), whole days; match backup_retention")
	var nodes stringList
	fs.Var(&nodes, "node-principal", "a principal nodes use, granted put only under repos/ and pools/ (repeatable): an IAM ARN on AWS, an access key id on versitygw")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if cfg.Bucket == "" {
		return errors.New("--bucket is required")
	}
	if *secretFile != "" {
		b, err := os.ReadFile(*secretFile) // #nosec G703 -- the operator names the file on their own command line
		if err != nil {
			return err
		}
		cfg.SecretKey = strings.TrimSpace(string(b))
	}
	cd, err := config.ParseDuration(*retention)
	if err != nil {
		return fmt.Errorf("--retention: %w", err)
	}
	d := cd.D()
	days := d / (24 * time.Hour)
	if days < 1 || d%(24*time.Hour) != 0 || days > 36500 {
		return fmt.Errorf("--retention %s: object lock takes whole days", *retention)
	}
	st, err := objstore.NewS3(cfg)
	if err != nil {
		return err
	}
	if err := st.InitBucket(ctx, int32(days), nodes); err != nil { // #nosec G115 -- bounded above
		return err
	}
	_, err = fmt.Fprintf(out, "bucket %s: versioning on, object lock compliance %dd, nodes write-only: %s\n",
		cfg.Bucket, days, strings.Join(nodes, ", "))
	return err
}
