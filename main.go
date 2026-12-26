package main

import "github.com/datapointchris/forge/cmd"

func main() {
	cmd.SetEmbeddedAssets(embeddedPreCommit, embeddedCI, embeddedMkDocs)
	cmd.Execute()
}
