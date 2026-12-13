package main

import _ "embed"

// licenseText is the project's license, embedded at build time.
//
// Embedding it is not decoration: the MIT grant in LICENSE.md requires the
// copyright notice and the permission notice to be included in all copies of
// the software, and a compiled binary is a copy. It also makes `sbxshell
// -license` work on a machine that has nothing but the .exe.
//
//go:embed LICENSE.md
var licenseText string
