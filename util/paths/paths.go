package paths

import "os"

func FileExist(path string) bool {
	return PathExist(path, false)
}

func DirExist(path string) bool {
	return PathExist(path, true)
}

func PathExist(path string, isDir bool) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir() == isDir
}
