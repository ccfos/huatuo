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

// Qualify reader ownership when probe setup fails, without loading BPF.
package main

import (
	"context"
	"errors"
	"fmt"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ccfos/huatuo/internal/bpf"
)

type attachTestReader struct {
	bpf.PerfEventReader
	closes   int
	closeErr error
}

func (r *attachTestReader) Close() error {
	r.closes++
	return r.closeErr
}

type attachTestBPF struct {
	bpf.BPF
	reader    *attachTestReader
	pipeErr   error
	attachErr error
	extra     []bpf.ProgramInfo
}

func (b *attachTestBPF) EventPipeByName(context.Context, string, uint32) (bpf.PerfEventReader, error) {
	if b.pipeErr != nil {
		return nil, b.pipeErr
	}
	return b.reader, nil
}

func (b *attachTestBPF) Info() (*bpf.Info, error) {
	programs := []bpf.ProgramInfo{
		{Name: "test_vfs_read", SectionName: "kprobe/vfs_read"},
	}
	return &bpf.Info{ProgramsInfo: append(programs, b.extra...)}, nil
}

func (b *attachTestBPF) AttachWithOptions([]bpf.AttachOption) error {
	return b.attachErr
}

func TestAttachAndEventPipeReaderOwnership(t *testing.T) {
	pipeErr := errors.New("event pipe failed")
	attachErr := fmt.Errorf("attach failed: %w", syscall.EIO)
	for _, test := range []struct {
		name               string
		pipeErr, attachErr error
		closeErr           error
		isSectionInvalid   bool
		closes             int
	}{
		{name: "success"},
		{name: "pipe_failure", pipeErr: pipeErr},
		{name: "option_failure", isSectionInvalid: true, closes: 1},
		{name: "attach_failure", attachErr: attachErr, closes: 1},
		{name: "option_close_failure", isSectionInvalid: true, closeErr: syscall.EBADF, closes: 1},
		{name: "attach_close_failure", attachErr: attachErr, closeErr: syscall.EBADF, closes: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := &attachTestBPF{
				reader: &attachTestReader{closeErr: test.closeErr}, pipeErr: test.pipeErr,
				attachErr: test.attachErr,
			}
			if test.isSectionInvalid {
				b.extra = []bpf.ProgramInfo{{Name: "test_invalid", SectionName: "invalid"}}
			}
			reader, err := attachAndEventPipe(context.Background(), b, true)
			switch {
			case test.pipeErr != nil:
				require.ErrorIs(t, err, test.pipeErr)
			case test.attachErr != nil:
				require.ErrorIs(t, err, test.attachErr)
			case test.isSectionInvalid:
				require.ErrorContains(t, err, "invalid section name")
			default:
				require.NoError(t, err)
				require.Same(t, b.reader, reader)
			}
			if err != nil {
				require.Nil(t, reader)
			}
			if test.closeErr != nil {
				require.ErrorIs(t, err, test.closeErr)
			}
			require.Equal(t, test.closes, b.reader.closes)
		})
	}
}

func TestIOProfilePairsFilesystemProbes(t *testing.T) {
	filesystemProbes := []bpf.AttachOption{
		{ProgramName: "bpf_anyfs_file_read_iter", Symbol: "ext4_file_read_iter"},
		{ProgramName: "bpf_anyfs_file_write_iter", Symbol: "ext4_file_write_iter"},
		{ProgramName: "bpf_anyfs_filemap_page_mkwrite", Symbol: "ext4_page_mkwrite"},
		{ProgramName: "bpf_anyfs_file_read_iter", Symbol: "xfs_file_read_iter"},
		{ProgramName: "bpf_anyfs_file_write_iter", Symbol: "xfs_file_write_iter"},
		{ProgramName: "bpf_anyfs_filemap_page_mkwrite", Symbol: "xfs_filemap_page_mkwrite"},
	}
	programs := []bpf.ProgramInfo{
		{Name: "io_profile_return", SectionName: "kretprobe/anyfs_file_read_write_iter"},
		{Name: "bpf_anyfs_file_read_iter", SectionName: "kprobe/anyfs_file_read_iter"},
		{Name: "bpf_anyfs_file_write_iter", SectionName: "kprobe/anyfs_file_write_iter"},
		{Name: "bpf_anyfs_filemap_page_mkwrite", SectionName: "kprobe/anyfs_filemap_page_mkwrite"},
	}
	options, err := buildAttachOptions(programs, filesystemProbes, false)
	require.NoError(t, err)
	require.Equal(t, filesystemProbes, options)

	options, err = buildAttachOptions(programs, filesystemProbes, true)
	require.NoError(t, err)
	returns := []bpf.AttachOption{
		{ProgramName: "io_profile_return", Symbol: "ext4_file_read_iter"},
		{ProgramName: "io_profile_return", Symbol: "ext4_file_write_iter"},
		{ProgramName: "io_profile_return", Symbol: "xfs_file_read_iter"},
		{ProgramName: "io_profile_return", Symbol: "xfs_file_write_iter"},
	}
	require.Equal(t, append(returns, filesystemProbes...), options)

	// Request the paired probes even if the supplied object is missing the
	// return program. AttachWithOptions must surface that error.
	options, err = buildAttachOptions(programs[1:], filesystemProbes, true)
	require.NoError(t, err)
	require.Equal(t, append(returns, filesystemProbes...), options)

	options, err = buildAttachOptions(append(programs, bpf.ProgramInfo{
		Name: "bpf_io_schedule", SectionName: "kprobe/io_schedule",
	}), nil, true)
	require.NoError(t, err)
	require.Equal(t, []bpf.AttachOption{{ProgramName: "bpf_io_schedule", Symbol: "io_schedule"}}, options)
}
