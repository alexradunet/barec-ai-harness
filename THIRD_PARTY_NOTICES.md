# Third-Party Notices

This repository incorporates or derives from the following third-party open-source works, whose licenses and notices
are reproduced below. The Go modules are not copied into this repository: `go.mod` names them, and they are compiled
into the binary together with Go's own runtime and standard library.

---

## 1. pi-mono (`@earendil-works/pi-coding-agent`, `@earendil-works/pi-ai`)

- **Used in:** `cmd/barec/agent.go` (the context-overflow error patterns). The Python version, from which they were
  ported, also used it for compaction (`src/freehand/runtime/compaction.py` in this repository's history).
- **Source:** https://github.com/badlogic/pi-mono — `packages/coding-agent/src/core/compaction/compaction.ts`,
  `packages/coding-agent/src/core/compaction/utils.ts`, `packages/coding-agent/src/core/messages.ts` and
  `packages/ai/src/utils/overflow.ts`
- **Changes:** Rewritten in Python for Freehand's provider-neutral message items, then in C, then in Go. Derived parts include
  the summary prefix and suffix, the default reserve and keep-recent token budgets, the cut-point selection, the
  character-based token estimate, the conversation serialization and summarization prompts, and the context-overflow
  error patterns.
- **License:** MIT License

```text
MIT License

Copyright (c) 2026 Earendil Inc.

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

---

## 2. goldmark (1.8.8)

- **Used in:** compiled into the program; `cmd/barec/markdown.go` draws its parse in the interactive session.
- **Source:** https://github.com/yuin/goldmark
- **Changes:** None.
- **License:** MIT License

```text
MIT License

Copyright (c) 2019 Yusuke Inuzuka

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

---

## 3. ergochat/readline (0.1.3)

- **Used in:** compiled into the program; the line editor of the prompt in `cmd/barec/repl.go`.
- **Source:** https://github.com/ergochat/readline
- **Changes:** None.
- **License:** MIT License

```text
The MIT License (MIT)

Copyright (c) 2015 Chzyer

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

---

## 4. golang.org/x/sys

- **Used in:** compiled into the program; the terminal's settings, file locks and polling.
- **Source:** https://cs.opensource.google/go/x/sys
- **Changes:** None.
- **License:** BSD 3-Clause License

```text
Copyright 2009 The Go Authors.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Redistributions in binary form must reproduce the above
copyright notice, this list of conditions and the following disclaimer
in the documentation and/or other materials provided with the
distribution.
   * Neither the name of Google LLC nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
```

---

## 5. Go

- **Used in:** its runtime and standard library are compiled into the program.
- **Source:** https://go.dev
- **Changes:** None.
- **License:** BSD 3-Clause License, with the same text and copyright notice as golang.org/x/sys above

```text
Copyright 2009 The Go Authors. See the license text of golang.org/x/sys above.
```

---

## 6. hax

- **Used in:** `docs/philosophy.md`, whose structure and some sentences are adapted from the same file in hax, and
  `cmd/barec/render.go` (the 256-color palette, and how a diff is recognized in a command's output). Some of the
  tests, marked there, are adapted from its tests.
- **Source:** https://github.com/OleksandrChekhovskyi/hax — `docs/philosophy.md`, its terminal renderer and `tests/`
- **Changes:** Rewritten for barec.
- **License:** MIT License

```text
Copyright (c) 2026 Oleksandr Chekhovskyi

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

---

## 7. Basm (0.0.1)

- **Used in:** `site/basm.css` and `site/basm.js`, for the website only. No part of it is in the program.
- **Source:** https://github.com/alexradunet/basm-design-system — Copyright (c) 2026 Alex Radu
- **Changes:** None.
- **License:** MIT License

```text
MIT License

Copyright (c) 2026 Alex Radu

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

---

## 8. Bricolage Grotesque

- **Used in:** `site/fonts/`, for the website only. No part of it is in the program.
- **Source:** https://github.com/ateliertriay/bricolage — Copyright 2022 The Bricolage Grotesque Project Authors
- **Changes:** None to the files copied from Basm, which are Latin subsets in WOFF2.
- **License:** SIL Open Font License, Version 1.1, in [site/fonts/OFL.txt](site/fonts/OFL.txt)
