# Security

geotiff-go is meant to read files from untrusted sources: a malformed file
should get an error, never a panic, a hang, or an allocation past
`Options.Limits`. A file that does otherwise is a security bug.

Please report one privately, through
[GitHub's vulnerability reporting](https://github.com/solomonsealed/geotiff-go/security/advisories/new),
rather than in a public issue. Attach the file, or the code that makes it, and
the call that fails. Fixes go into the latest release.
