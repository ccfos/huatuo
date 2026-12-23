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

package bpf

import (
	"errors"
	"io"
	"path/filepath"
	"reflect"

	"github.com/cilium/ebpf"
)

type bpfSourceType uint8

const (
	bpfSourceTypeUnset bpfSourceType = iota
	bpfSourceTypeFile
	bpfSourceTypeReader
	bpfSourceTypeSpec
)

// ObjectSource identifies a BPF object and where to read it. Construct one
// with FromFile, FromPath, FromReader, or FromSpec.
type ObjectSource struct {
	name       string
	path       *string // An explicit file path overrides lookup in DefaultObjDir.
	sourceType bpfSourceType
	reader     io.ReaderAt
	spec       *ebpf.CollectionSpec
}

// FromFile selects the named ELF file in DefaultObjDir.
func FromFile(name string) ObjectSource {
	return ObjectSource{
		sourceType: bpfSourceTypeFile,
		name:       name,
	}
}

// FromPath reads the ELF at path and identifies the loaded object by name.
// Relative paths are resolved against the working directory.
func FromPath(name, path string) ObjectSource {
	return ObjectSource{
		sourceType: bpfSourceTypeFile,
		name:       name,
		path:       &path,
	}
}

// FromReader borrows r for the duration of LoadWithOptions. The caller owns r.
func FromReader(name string, r io.ReaderAt) ObjectSource {
	return ObjectSource{
		sourceType: bpfSourceTypeReader,
		name:       name,
		reader:     r,
	}
}

// FromSpec uses a copy of spec on each load, preserving the caller's edits.
func FromSpec(name string, spec *ebpf.CollectionSpec) ObjectSource {
	return ObjectSource{
		sourceType: bpfSourceTypeSpec,
		name:       name,
		spec:       spec,
	}
}

func (s ObjectSource) collectionSpec(dir string) (*ebpf.CollectionSpec, error) {
	switch s.sourceType {
	case bpfSourceTypeFile:
		if s.path != nil {
			return ebpf.LoadCollectionSpec(*s.path)
		}
		return ebpf.LoadCollectionSpec(filepath.Join(dir, s.name))
	case bpfSourceTypeReader:
		// An io.ReaderAt can contain a nil *os.File or *bytes.Reader.
		r := reflect.ValueOf(s.reader)
		if !r.IsValid() || (r.Kind() == reflect.Pointer && r.IsNil()) {
			return nil, errors.New("nil ELF reader")
		}
		return ebpf.LoadCollectionSpecFromReader(s.reader)
	case bpfSourceTypeSpec:
		if s.spec == nil {
			return nil, errors.New("nil collection spec")
		}
		return s.spec.Copy(), nil
	default:
		return nil, errors.New("unknown BPF object source")
	}
}
