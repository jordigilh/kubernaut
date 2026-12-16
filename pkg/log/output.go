/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package log

import (
	"fmt"
	"io"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// writerSinkScheme is the zap sink scheme that maps an output path back to
// an io.Writer passed in Options.Output. zap only builds loggers from output
// paths (zap.Config.Build), so the writer is registered under a unique path
// and the logger keeps going through the same Build call as production.
const writerSinkScheme = "kubelog-writer"

var (
	writerSinkOnce sync.Once
	writerSinkErr  error
	writerSinkID   atomic.Uint64
	writerSinks    sync.Map // id (string) -> io.Writer, removed once zap opens it
)

// writerSink adapts an io.Writer to zap.Sink. Close is a no-op: the caller
// owns the writer.
type writerSink struct {
	zapcore.WriteSyncer
}

func (writerSink) Close() error { return nil }

// writerOutputPath registers w and returns the output path that resolves to
// it. It panics only if zap refuses the scheme registration, which can't
// happen for a fixed, valid scheme registered once.
func writerOutputPath(w io.Writer) string {
	writerSinkOnce.Do(func() {
		writerSinkErr = zap.RegisterSink(writerSinkScheme, func(u *url.URL) (zap.Sink, error) {
			v, _ := writerSinks.LoadAndDelete(u.Host)
			registered, ok := v.(io.Writer)
			if !ok {
				return nil, fmt.Errorf("no writer registered for %s", u.String())
			}
			return writerSink{WriteSyncer: zapcore.AddSync(registered)}, nil
		})
	})
	if writerSinkErr != nil {
		panic(fmt.Sprintf("register %s sink: %v", writerSinkScheme, writerSinkErr))
	}
	id := strconv.FormatUint(writerSinkID.Add(1), 10)
	writerSinks.Store(id, w)
	return writerSinkScheme + "://" + id
}
