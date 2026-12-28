// Copyright 2026 The HuaTuo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tracing

import (
	"errors"

	"github.com/ccfos/huatuo/internal/toolstream"
	domain "github.com/ccfos/huatuo/pkg/tracing"
)

// RegisterStoreService installs the shared remote-output receiver before the server starts.
func RegisterStoreService(server *toolstream.Server, writer *DocumentWriter) error {
	if server == nil || writer == nil {
		return errors.New("register tracing store: server and writer are required")
	}
	receiver := &streamReceiver{
		writer:  writer,
		outputs: registeredOutputs(),
	}
	toolstream.Register(server, domain.StoreServiceName, receiver.HandleStream)
	return nil
}
