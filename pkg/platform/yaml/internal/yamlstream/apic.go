// Copyright (c) 2011-2019 Canonical Ltd
// Copyright (c) 2006-2010 Kirill Simonov
//
// Permission is hereby granted, free of charge, to any person obtaining a copy of
// this software and associated documentation files (the "Software"), to deal in
// the Software without restriction, including without limitation the rights to
// use, copy, modify, merge, publish, distribute, sublicense, and/or sell copies
// of the Software, and to permit persons to whom the Software is furnished to do
// so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.

package yamlstream

import "io"

func yaml_insert_token(parser *yaml_parser_t, pos int, token *yaml_token_t) {
	// Check if we can move the queue at the beginning of the buffer.
	if parser.tokens_head > 0 && len(parser.tokens) == cap(parser.tokens) {
		if parser.tokens_head != len(parser.tokens) {
			copy(parser.tokens, parser.tokens[parser.tokens_head:])
		}
		parser.tokens = parser.tokens[:len(parser.tokens)-parser.tokens_head]
		parser.tokens_head = 0
	}
	parser.tokens = append(parser.tokens, *token)
	if pos < 0 {
		return
	}
	copy(parser.tokens[parser.tokens_head+pos+1:], parser.tokens[parser.tokens_head+pos:])
	parser.tokens[parser.tokens_head+pos] = *token
}

// Create a new parser object.
func yaml_parser_initialize(parser *yaml_parser_t) bool {
	*parser = yaml_parser_t{
		raw_buffer: make([]byte, 0, input_raw_buffer_size),
		buffer:     make([]byte, 0, input_buffer_size),
	}
	return true
}

// Destroy a parser object.
func yaml_parser_delete(parser *yaml_parser_t) {
	*parser = yaml_parser_t{}
}

// Reader read handler.
func yaml_reader_read_handler(parser *yaml_parser_t, buffer []byte) (n int, err error) {
	return parser.input_reader.Read(buffer)
}

// Byte-slice read handler.
func yaml_bytes_read_handler(parser *yaml_parser_t, buffer []byte) (n int, err error) {
	if parser.input_pos >= len(parser.input_bytes) {
		return 0, io.EOF
	}
	n = copy(buffer, parser.input_bytes[parser.input_pos:])
	parser.input_pos += n
	return n, nil
}

// Set a file input.
func yaml_parser_set_input_reader(parser *yaml_parser_t, r io.Reader) {
	if parser.read_handler != nil {
		panic("must set the input source only once")
	}
	parser.read_handler = yaml_reader_read_handler
	parser.input_reader = r
}

// Reset the parser to read from an in-memory byte slice, reusing internal
// buffers when their capacities are modest.
func yaml_parser_reset_bytes(parser *yaml_parser_t, data []byte) {
	rawBuf := parser.raw_buffer
	if cap(rawBuf) < input_raw_buffer_size || cap(rawBuf) > 64<<10 {
		rawBuf = make([]byte, 0, input_raw_buffer_size)
	} else {
		rawBuf = rawBuf[:0]
	}
	buf := parser.buffer
	if cap(buf) < input_buffer_size || cap(buf) > 64<<10 {
		buf = make([]byte, 0, input_buffer_size)
	} else {
		buf = buf[:0]
	}
	tokens := parser.tokens
	if cap(tokens) > 256 {
		tokens = nil
	} else if cap(tokens) > 0 {
		clear(tokens[:cap(tokens)])
		tokens = tokens[:0]
	}
	indents := parser.indents
	if cap(indents) > 64 {
		indents = nil
	} else {
		indents = indents[:0]
	}
	simpleKeys := parser.simple_keys
	if cap(simpleKeys) > 64 {
		simpleKeys = nil
	} else {
		simpleKeys = simpleKeys[:0]
	}
	states := parser.states
	if cap(states) > 128 {
		states = nil
	} else {
		states = states[:0]
	}
	marks := parser.marks
	if cap(marks) > 128 {
		marks = nil
	} else {
		marks = marks[:0]
	}
	*parser = yaml_parser_t{
		read_handler: yaml_bytes_read_handler,
		input_bytes:  data,
		raw_buffer:   rawBuf,
		buffer:       buf,
		tokens:       tokens,
		indents:      indents,
		simple_keys:  simpleKeys,
		states:       states,
		marks:        marks,
	}
}

// Free any memory allocated for an event object.
func yaml_event_delete(event *yaml_event_t) {
	*event = yaml_event_t{}
}
