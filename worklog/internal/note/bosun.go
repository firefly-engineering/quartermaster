package note

// BosunSection renders a `## Bosun` section holding list, its lines, to add to a note that
// lacks one: the home of the work items that belong to no project (spec §4.1), today bosun's
// events of a tick that no project owns.
func (r Renderer) BosunSection(list []byte) []byte {
	return []byte("## " + BosunSection + "\n\n" + string(list))
}
