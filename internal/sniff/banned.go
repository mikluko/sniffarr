package sniff

import (
	"fmt"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// judge returns the verdict of rules.Judge on the name and files.
func judge(name string, files []File) rules.Reason {
	fs := make([]rules.File, len(files))
	for i, f := range files {
		fs[i] = rules.File{Path: f.Path, Size: f.Size}
	}
	return rules.Judge(name, fs).Reason()
}

// judgeInfo returns the verdict of rules.Judge on the name and the file paths
// of the info dictionary.
func judgeInfo(info []byte) (rules.Reason, error) {
	var mi metainfo.Info
	if err := bencode.Unmarshal(info, &mi); err != nil {
		return rules.Accept, fmt.Errorf("info: %w", err)
	}
	var files []File
	for _, f := range mi.UpvertedFiles() {
		files = append(files, File{Path: f.DisplayPath(&mi), Size: f.Length})
	}
	return judge(mi.BestName(), files), nil
}
