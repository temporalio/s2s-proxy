package main

import (
	"bytes"
	"fmt"
	"go/format"
	"io"

	"go.temporal.io/server/common/log"
)

// generate returns the formatted source of RepairInvalidUTF8. dump, when not
// nil, receives the matched path tree for debugging.
func generate(logger log.Logger, dump io.Writer) ([]byte, error) {
	e := buildUTF8(logger)

	if dump != nil {
		e.root.Dump(dump)
	}

	var buf bytes.Buffer
	if err := e.Generate(&buf); err != nil {
		return nil, err
	}

	src, err := format.Source(buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("generated code does not parse: %w", err)
	}

	return src, nil
}
