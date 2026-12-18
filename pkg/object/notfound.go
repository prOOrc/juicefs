/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package object

import (
	"fmt"

	"github.com/juicedata/juicefs/pkg/utils"
)

// NotFoundError — the storage answer "object absent" to Get: the object key,
// HTTP status, service error code and the original client error (available
// via Unwrap).
type NotFoundError struct {
	Key    string
	Status int
	Code   string
	Err    error
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("object %q not found (status %d, code %q): %v", e.Key, e.Status, e.Code, e.Err)
}

func (e *NotFoundError) Unwrap() error        { return e.Err }
func (e *NotFoundError) Is(target error) bool { return target == utils.ErrObjectNotFound }

func notFound(key string, status int, code string, err error) error {
	return &NotFoundError{Key: key, Status: status, Code: code, Err: err}
}
