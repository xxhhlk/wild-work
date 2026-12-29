// restore.go 响应侧工具名还原：请求里把非法工具名净化后，模型回来的
// tool_calls.function.name 是净化名，不让客户端看到，需要改回原名。
//
// SSE 每个 data 行是一段完整 JSON，按行处理即可保持流式；只有包含
// "tool_calls" 的行才做替换，正文里的同名文本不会被误改。
package upstream

import (
	"bufio"
	"bytes"
	"io"
	"strings"
)

func restoreNames(rc io.ReadCloser, names map[string]string) io.ReadCloser {
	if rc == nil || len(names) == 0 {
		return rc
	}
	pairs := make([]string, 0, len(names)*4)
	for safe, orig := range names {
		pairs = append(pairs, `"name":"`+safe+`"`, `"name":"`+orig+`"`)
		pairs = append(pairs, `"name": "`+safe+`"`, `"name": "`+orig+`"`)
	}
	return &nameRestorer{
		src:  rc,
		br:   bufio.NewReaderSize(rc, 64*1024),
		repl: strings.NewReplacer(pairs...),
	}
}

type nameRestorer struct {
	src     io.ReadCloser
	br      *bufio.Reader
	repl    *strings.Replacer
	pending []byte
	err     error
}

func (n *nameRestorer) Read(p []byte) (int, error) {
	for len(n.pending) == 0 {
		if n.err != nil {
			return 0, n.err
		}
		line, err := n.br.ReadBytes('\n')
		if len(line) > 0 {
			n.pending = n.rename(line)
		}
		if err != nil {
			n.err = err
		}
	}
	copied := copy(p, n.pending)
	n.pending = n.pending[copied:]
	return copied, nil
}

func (n *nameRestorer) rename(line []byte) []byte {
	if !bytes.Contains(line, []byte(`"tool_calls"`)) {
		return line
	}
	out := n.repl.Replace(string(line))
	if out == string(line) {
		return line
	}
	return []byte(out)
}

func (n *nameRestorer) Close() error { return n.src.Close() }
