// Package skills embeds the same agent instructions distributed in the repository.
package skills

import _ "embed"

//go:embed research-archive-git/SKILL.md
var Guide string

//go:embed research-archive-git/references/server.md
var Server string

//go:embed research-archive-git/references/client.md
var Client string
