package incremental

import "io/fs"

func hardLinks(fs.FileInfo) int { return 1 }
