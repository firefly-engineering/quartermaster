# The packages build, the skill bundle builds with the package's version and its
# manifest lists every skill under skills/, and the home-manager modules install the binaries
# and emit quartermaster/worklog.toml and bosun.toml. bosun's module also installs the timer for
# the platform being checked (launchd on darwin, systemd on Linux) and refuses to be enabled
# without an interval.
{
  self,
  nixpkgs,
  home-manager,
  system,
}:
let
  pkgs = nixpkgs.legacyPackages.${system};
  qm = self.packages.${system};
  homeWith =
    extra:
    home-manager.lib.homeManagerConfiguration {
      inherit pkgs;
      modules = [
        self.homeManagerModules.default
        {
          home = {
            username = "check";
            homeDirectory = if pkgs.stdenv.hostPlatform.isDarwin then "/Users/check" else "/home/check";
            stateVersion = "25.11";
          };
          # nix-pins pairs its own nixpkgs and home-manager; the release check is theirs to keep.
          home.enableNixpkgsReleaseCheck = false;
        }
        extra
      ];
    };
  home = homeWith {
    programs.quartermaster.worklog = {
      enable = true;
      settings.vault.repo = "/vault";
    };
    programs.quartermaster.bosun = {
      enable = true;
      interval = 300;
    };
  };
  inherit (home) config;
  noInterval = homeWith { programs.quartermaster.bosun.enable = true; };
  # Home-manager turns a failed assertion into a throw when the activation package is built.
  refusesNoInterval = !(builtins.tryEval noInterval.activationPackage.drvPath).success;
  timer =
    if pkgs.stdenv.hostPlatform.isDarwin then
      config.launchd.agents.bosun.config.StartInterval == 300
      &&
        config.launchd.agents.bosun.config.ProgramArguments == [
          (pkgs.lib.getExe qm.bosun)
          "tick"
        ]
    else
      config.systemd.user.timers.bosun.Timer.OnUnitActiveSec == "300s"
      && config.systemd.user.services.bosun.Service.ExecStart == [ "${pkgs.lib.getExe qm.bosun} tick" ];
in
assert builtins.elem qm.worklog config.home.packages;
assert builtins.elem qm.bosun config.home.packages;
assert timer;
assert refusesNoInterval;
{
  package = qm.worklog;
  bosun = qm.bosun;
  skills = pkgs.runCommand "quartermaster-skills-check" { nativeBuildInputs = [ pkgs.jq ]; } ''
    jq -e --arg v ${qm.worklog.version} '.version == $v' \
      ${qm.skills}/.claude-plugin/plugin.json
    for dir in ${../skills}/*/; do
      skill=$(basename "$dir")
      jq -e --arg s "./skills/$skill" 'any(.skills[]; . == $s)' \
        ${qm.skills}/.claude-plugin/plugin.json
      test -f ${qm.skills}/skills/$skill/SKILL.md
    done
    test -x ${qm.skills}/skills/worktree-build-cache/scripts/bench-cache.sh
    touch "$out"
  '';
  module = pkgs.runCommand "worklog-module-check" { } ''
    grep -qFx 'repo = "/vault"' ${config.xdg.configFile."quartermaster/worklog.toml".source}
    touch "$out"
  '';
}
