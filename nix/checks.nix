# The packages build, the skill bundle builds with the package's version and its
# manifest lists every skill under skills/, and the home-manager modules install the binaries,
# check and emit quartermaster/worklog.toml and bosun.toml, and refuse invalid configs at build
# time. bosun's module also installs the timer for the platform being checked (launchd on darwin,
# systemd on Linux) and refuses to be enabled without an interval. The example guest of a `vm`
# environment evaluates, and has the installer the worklog builds, which reads the variables it sets; given a
# public key, it lets that in, refuses passwords, and has jj and sudo with no password. The example image of a
# `container` environment evaluates, on every system, for the Linux of its architecture.
{
  self,
  nixpkgs,
  devbox,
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
  tildeWorklog = homeWith {
    programs.quartermaster.worklog = {
      enable = true;
      settings.vault.repo = "~/vault";
    };
  };
  badWorklog = homeWith {
    programs.quartermaster.worklog = {
      enable = true;
      settings.tiers.default = "claude";
    };
  };
  badBosun = homeWith {
    programs.quartermaster.bosun = {
      enable = true;
      interval = 300;
      settings.bogus = 1;
    };
  };
  refusedWorklog =
    pkgs.testers.testBuildFailure
      badWorklog.config.xdg.configFile."quartermaster/worklog.toml".source;
  refusedBosun =
    pkgs.testers.testBuildFailure
      badBosun.config.xdg.configFile."quartermaster/bosun.toml".source;
  inherit (home) config;
  noInterval = homeWith { programs.quartermaster.bosun.enable = true; };
  # Home-manager turns a failed assertion into a throw when the activation package is built.
  refusesNoInterval = !(builtins.tryEval noInterval.activationPackage.drvPath).success;
  withExtraPath = homeWith {
    programs.quartermaster.bosun = {
      enable = true;
      interval = 300;
      extraPath = [ "/opt/homebrew/bin" ];
    };
  };
  withEnv = homeWith {
    programs.quartermaster.bosun = {
      enable = true;
      interval = 300;
      environment.SSH_AUTH_SOCK = "/run/my agent.sock";
    };
  };
  envPathSet = homeWith {
    programs.quartermaster.bosun = {
      enable = true;
      interval = 300;
      environment.PATH = "/x";
    };
  };
  refusesEnvPath = !(builtins.tryEval envPathSet.activationPackage.drvPath).success;
  # The extra variable sits beside PATH on the platform being checked.
  envExtra =
    if pkgs.stdenv.hostPlatform.isDarwin then
      withEnv.config.launchd.agents.bosun.config.EnvironmentVariables.SSH_AUTH_SOCK
      == "/run/my agent.sock"
      && envPath withEnv == timerPath withEnv [ ]
    else
      builtins.elem "\"SSH_AUTH_SOCK=/run/my agent.sock\"" withEnv.config.systemd.user.services.bosun.Service.Environment
      && envPath withEnv == timerPath withEnv [ ];
  spaced = homeWith {
    programs.quartermaster.bosun = {
      enable = true;
      interval = 300;
      extraPath = [ "/opt/my dir/bin" ];
    };
  };
  # bosun without worklog: no worklog command is derived.
  bosunOnly = homeWith {
    programs.quartermaster.bosun = {
      enable = true;
      interval = 300;
    };
  };
  pace = {
    probeInterval = 30;
    activeInterval = 60;
    idleInterval = 300;
    activeHold = 900;
  };
  pacedHome = homeWith {
    programs.quartermaster.worklog = {
      enable = true;
      settings.vault.repo = "/vault";
    };
    programs.quartermaster.bosun = pace // {
      enable = true;
    };
  };
  halfPaced = homeWith {
    programs.quartermaster.bosun = {
      enable = true;
      interval = 300;
      probeInterval = 30;
    };
  };
  refusesHalfPace = !(builtins.tryEval halfPaced.activationPackage.drvPath).success;
  # The pace is launchd's: it replaces the interval there, and Linux refuses it without one.
  paceTimer =
    if pkgs.stdenv.hostPlatform.isDarwin then
      let
        job = pacedHome.config.launchd.agents.bosun.config;
      in
      job.StartInterval == 30
      && job.WatchPaths == [ "/Users/check/.local/share/quartermaster/bosun/wake" ]
      && boundTick pacedHome == "300s"
      && pacedHome.config.programs.quartermaster.bosun.settings.pace.probe == "30s"
      # A config with only `interval` yields the job it did before.
      && config.launchd.agents.bosun.config.WatchPaths == null
      && !(config.programs.quartermaster.bosun.settings ? pace)
    else
      !(builtins.tryEval pacedHome.activationPackage.drvPath).success;
  overridden = homeWith {
    programs.quartermaster.worklog.enable = true;
    programs.quartermaster.bosun = {
      enable = true;
      interval = 300;
      settings.worklog.command = "/custom/worklog";
      settings.backoff.tick = "10m";
    };
  };
  # The timer's PATH: the profile's bin, then the extra entries, then the system defaults.
  timerPath =
    cfg: extra:
    pkgs.lib.concatStringsSep ":" (
      [ "${cfg.config.home.profileDirectory}/bin" ]
      ++ extra
      ++ [
        "/usr/bin"
        "/bin"
        "/usr/sbin"
        "/sbin"
        "/run/current-system/sw/bin"
      ]
    );
  envPath =
    cfg:
    if pkgs.stdenv.hostPlatform.isDarwin then
      pkgs.lib.attrByPath [
        "launchd"
        "agents"
        "bosun"
        "config"
        "EnvironmentVariables"
        "PATH"
      ] null cfg.config
    else
      pkgs.lib.removeSuffix "\"" (
        pkgs.lib.removePrefix "\"PATH=" (
          pkgs.lib.findFirst (pkgs.lib.hasPrefix "\"PATH=") "" (
            pkgs.lib.attrByPath [ "systemd" "user" "services" "bosun" "Service" "Environment" ] [ ] cfg.config
          )
        )
      );
  workPath =
    envPath home == timerPath home [ ]
    && envPath withExtraPath == timerPath withExtraPath [ "/opt/homebrew/bin" ];
  boundCommand =
    cfg:
    pkgs.lib.attrByPath [
      "programs"
      "quartermaster"
      "bosun"
      "settings"
      "worklog"
      "command"
    ] null cfg.config;
  workCommand =
    boundCommand home == pkgs.lib.getExe qm.worklog
    && boundCommand overridden == "/custom/worklog"
    && boundCommand bosunOnly == null;
  # The backoff's tick is derived from the interval; an explicit one in settings wins.
  boundTick =
    cfg:
    pkgs.lib.attrByPath [
      "programs"
      "quartermaster"
      "bosun"
      "settings"
      "backoff"
      "tick"
    ] null cfg.config;
  backoffTick =
    boundTick home == "300s" && boundTick withExtraPath == "300s" && boundTick overridden == "10m";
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
      && config.systemd.user.services.bosun.Service.KillMode == "process"
      && config.systemd.user.services.bosun.Service.ExecStart == [ "${pkgs.lib.getExe qm.bosun} tick" ];
  # The example of docs/spec.md §3, against this flake. Its nixpkgs-unstable is this flake's nixpkgs, which
  # follows the same branch at the commit locked here: this shows that the example evaluates, and nothing of
  # the version of claude-code a guest gets, which may be newer than this one.
  guest =
    ((import ../docs/examples/guest/flake.nix).outputs {
      quartermaster = self;
      nixpkgs-unstable = nixpkgs;
    }).nixosConfigurations.agent.config;
  # The same guest as the worklog evaluates it, with the variable of its public key set.
  guestKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA check";
  keyedGuest =
    ((import ../docs/examples/guest/flake.nix).outputs {
      nixpkgs-unstable = nixpkgs;
      quartermaster.lib.mkGuest = import ./guest.nix {
        inherit devbox;
        getEnv =
          name:
          if name == names.parentPublicKeyVar then builtins.toFile "guest-key.pub" "${guestKey}\n" else "";
      };
    }).nixosConfigurations.agent.config;
  guestLetsKeyIn = keyedGuest.users.users.devbox.openssh.authorizedKeys.keys == [ guestKey ];
  guestRefusesPasswords =
    let
      sshd = keyedGuest.services.openssh.settings;
    in
    !keyedGuest.users.mutableUsers
    && !sshd.PasswordAuthentication
    && !sshd.KbdInteractiveAuthentication
    && sshd.PermitRootLogin == "no";
  guestHasSudo = !keyedGuest.security.sudo.wheelNeedsPassword;
  guestHasJJ = builtins.any (
    p: pkgs.lib.getName p == "jujutsu"
  ) keyedGuest.environment.systemPackages;
  # The names of devbox's that worklog/internal/vm uses, from the file it embeds.
  names = builtins.fromJSON (builtins.readFile ../worklog/internal/vm/devbox.json);
  installer = pkgs.lib.attrByPath (pkgs.lib.splitString "." names.installer) (throw ''
    a guest made with lib.mkGuest has no config.${names.installer}, which the worklog builds:
    worklog/internal/vm/devbox.json and the devbox pinned in flake.lock disagree'') guest;
  # devbox ignores a variable it does not know, so no evaluation shows a renamed one: its source is
  # searched for the call that reads each. The names alone would match its comments.
  installerSource = builtins.readFile "${devbox}/modules/tart/installer.nix";
  readVariables =
    map
      (
        name:
        if pkgs.lib.hasInfix ''getEnv "${name}"'' installerSource then
          name
        else
          throw ''
            devbox's modules/tart/installer.nix has no getEnv "${name}", a variable the worklog sets:
            worklog/internal/vm/devbox.json and the devbox pinned in flake.lock disagree''
      )
      [
        names.parentPublicKeyVar
        names.privateKeyVar
      ];
  # What the worklog's switch to the whole configuration needs of the system the installer writes:
  # `nix copy` goes in as root with the environment's key, and the user sets the system with sudo. That
  # system is text in the installer, so no evaluation shows it either.
  bootstrapAllows =
    map
      (
        line:
        if pkgs.lib.hasInfix line installerSource then
          true
        else
          throw ''
            devbox's modules/tart/installer.nix no longer has the line
              ${line}
            in the system it installs, which worklog/internal/vm needs to switch a base to its whole
            configuration (VM.copy, VM.bootNext): see that the new devbox still allows it''
      )
      [
        "users.users.root.openssh.authorizedKeys.keys = [ \"\${parentPubKey}\" ];"
        "settings.PermitRootLogin = \"yes\";"
        "security.sudo.wheelNeedsPassword = false;"
      ];
  # The example of docs/spec.md §3 for a `container`, against this flake.
  containerImage =
    ((import ../docs/examples/container/flake.nix).outputs {
      quartermaster = self;
      inherit nixpkgs;
    }).packages."${pkgs.stdenv.hostPlatform.parsed.cpu.name}-linux".agent;
  # Evaluated and not built: without its context, a path is text and no dependency.
  evaluated = drv: builtins.unsafeDiscardStringContext drv.drvPath;
in
assert builtins.elem qm.worklog config.home.packages;
assert builtins.elem qm.bosun config.home.packages;
assert timer;
assert refusesNoInterval;
assert workPath;
assert envExtra;
assert refusesEnvPath;
assert workCommand;
assert backoffTick;
assert refusesHalfPace;
assert paceTimer;
assert guestLetsKeyIn;
assert guestRefusesPasswords;
assert guestHasSudo;
assert guestHasJJ;
assert builtins.all (allowed: allowed) bootstrapAllows;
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
  guest = pkgs.runCommand "quartermaster-guest-check" { } ''
    echo ${evaluated installer} ${evaluated guest.system.build.toplevel} \
      ${evaluated keyedGuest.system.build.toplevel} ${toString readVariables} > "$out"
  '';
  container = pkgs.runCommand "quartermaster-container-check" { } ''
    echo ${evaluated containerImage} > "$out"
  '';
  module = pkgs.runCommand "worklog-module-check" { } ''
    grep -qFx 'repo = "/vault"' ${config.xdg.configFile."quartermaster/worklog.toml".source}
    grep -qFx 'repo = "~/vault"' ${
      tildeWorklog.config.xdg.configFile."quartermaster/worklog.toml".source
    }
    grep -qF '[tiers] is gone' ${refusedWorklog}/testBuildFailure.log
    test "$(cat ${refusedWorklog}/testBuildFailure.exit)" = 1
    touch "$out"
  '';
  bosun-module =
    let
      bosunToml = config.xdg.configFile."quartermaster/bosun.toml".source;
    in
    pkgs.runCommand "bosun-module-check" { } ''
      grep -qFx '[worklog]' ${bosunToml}
      grep -qFx 'command = "${pkgs.lib.getExe qm.worklog}"' ${bosunToml}
      grep -qFx '[backoff]' ${bosunToml}
      grep -qFx 'tick = "300s"' ${bosunToml}
      ${pkgs.lib.optionalString pkgs.stdenv.hostPlatform.isDarwin ''
        paced=${pacedHome.config.xdg.configFile."quartermaster/bosun.toml".source}
        grep -qFx '[pace]' "$paced"
        grep -qFx 'active = "60s"' "$paced"
        grep -qFx 'hold = "900s"' "$paced"
        grep -qFx 'wake = "/Users/check/.local/share/quartermaster/bosun/wake"' \
          ${pacedHome.config.xdg.configFile."quartermaster/worklog.toml".source}
      ''}
      grep -qF 'unknown key bogus' ${refusedBosun}/testBuildFailure.log
      test "$(cat ${refusedBosun}/testBuildFailure.exit)" = 1
      ${pkgs.lib.optionalString (!pkgs.stdenv.hostPlatform.isDarwin) ''
        # The rendered unit quotes the whole assignment, so a PATH entry with a space stays one value.
        grep -qFx 'Environment="PATH=${timerPath spaced [ "/opt/my dir/bin" ]}"' \
          ${spaced.config.xdg.configFile."systemd/user/bosun.service".source}
      ''}
      touch "$out"
    '';
}
