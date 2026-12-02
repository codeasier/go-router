/*
default_instructions.txt is the decoded CODEX_DEFAULT_INSTRUCTIONS literal
from 9router (https://github.com/decolua/9router), pinned to:
https://github.com/codeasier/9router/blob/dc5081566f5a68d9937690c179f09f211673030a/open-sse/config/codexInstructions.js

MIT License

Copyright (c) 2024-2026 decolua and contributors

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
*/

package codexcatal

import (
	_ "embed"
	"strings"
)

//go:embed default_instructions.txt
var defaultInstructionsText string

// The text file ends with a newline; the upstream literal does not.
var defaultInstructions = strings.TrimSuffix(defaultInstructionsText, "\n")
