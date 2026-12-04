package mirror

import (
	"context"
	"errors"
	"fmt"

	"github.com/mtgban/simplecloud"
)

// BundleObjectPath is where one set's bundle of the given hash is stored.
func BundleObjectPath(code, hash string) string {
	return "bundles/" + code + "-" + hash + ".zip"
}

// errNoDelete reports a backend that cannot delete objects.
var errNoDelete = errors.New("mirror: backend does not support deletion")

// deleteObject removes the object at path, which is the path it was written
// at. An object that is already gone is a success.
func deleteObject(ctx context.Context, bucket simplecloud.ReadWriter, path string) error {
	d, ok := bucket.(simplecloud.Deleter)
	if !ok {
		return fmt.Errorf("%w: %T", errNoDelete, bucket)
	}
	return d.Delete(ctx, path)
}
