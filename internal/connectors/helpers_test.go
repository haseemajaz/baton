package connectors

import "os"

func mkdirAll(p string) error     { return os.MkdirAll(p, 0o755) }
func writeFile(p, s string) error { return os.WriteFile(p, []byte(s), 0o600) }
