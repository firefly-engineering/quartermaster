package run

// programs are p for every project.
func programs(p Programs) func(string) Programs { return func(string) Programs { return p } }

// setJJ, setGit and setGH put r in the place of one of d's programs, for every project.
func setJJ(d *Deps, r Runner)  { replace(d, func(p *Programs) { p.JJ = r }) }
func setGit(d *Deps, r Runner) { replace(d, func(p *Programs) { p.Git = r }) }
func setGH(d *Deps, r Runner)  { replace(d, func(p *Programs) { p.GH = r }) }

func replace(d *Deps, edit func(*Programs)) {
	was := d.Programs
	d.Programs = func(repo string) Programs {
		var p Programs
		if was != nil {
			p = was(repo)
		}
		edit(&p)
		return p
	}
}
