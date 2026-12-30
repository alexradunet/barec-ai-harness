// Package barec holds what is compiled into the binary byte for byte: the system prompt and the built-in skills.
// The program itself is cmd/barec.
package barec

import _ "embed"

// PromptMD is prompt.md, the system prompt.
//
//go:embed prompt.md
var PromptMD string

// SkillContextMD is skills/context/SKILL.md.
//
//go:embed skills/context/SKILL.md
var SkillContextMD string

// SkillMemoryMD is skills/memory/SKILL.md.
//
//go:embed skills/memory/SKILL.md
var SkillMemoryMD string
