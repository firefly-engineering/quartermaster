# programs.quartermaster.bosun for home-manager (docs/bosun.md): the bosun binary, `settings`
# projected into quartermaster/bosun.toml, and a timer running `bosun tick` every `interval`
# seconds: a launchd agent on darwin, a systemd user service and timer on Linux.
{ packages }:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.programs.quartermaster.bosun;
  toml = pkgs.formats.toml { };
  inherit (pkgs.stdenv.hostPlatform) isDarwin;
  scheduled = cfg.enable && cfg.interval != null;
  logDir = "${config.home.homeDirectory}/.local/share/quartermaster/bosun";
in
{
  options.programs.quartermaster.bosun = {
    enable = lib.mkEnableOption "bosun";

    package = lib.mkOption {
      type = lib.types.package;
      default = packages.${pkgs.stdenv.hostPlatform.system}.bosun;
      defaultText = lib.literalMD "bosun, from this flake";
      description = "The bosun binary.";
    };

    interval = lib.mkOption {
      type = lib.types.nullOr lib.types.ints.positive;
      default = null;
      example = 300;
      description = ''
        Seconds between the start of one `bosun tick` and the next. There is no default: how
        often bosun acts is the developer's to state, so enabling bosun without it fails.
        Whole seconds, because launchd's `StartInterval` takes nothing else, and one number
        gives both platforms the same schedule.
      '';
    };

    settings = lib.mkOption {
      inherit (toml) type;
      default = { };
      example = lib.literalExpression "{ }";
      description = "bosun.toml, key for key (docs/bosun.md).";
    };
  };

  config = lib.mkIf cfg.enable (
    lib.mkMerge [
      {
        assertions = [
          {
            assertion = cfg.interval != null;
            message = "programs.quartermaster.bosun.interval is not set: state, in seconds, how often `bosun tick` runs; bosun has no default.";
          }
        ];
        home.packages = [ cfg.package ];
        xdg.configFile."quartermaster/bosun.toml" = lib.mkIf (cfg.settings != { }) {
          source = toml.generate "bosun.toml" cfg.settings;
        };
      }

      (lib.mkIf (scheduled && isDarwin) {
        # launchd does not create the directory it writes the logs to.
        home.file."${logDir}/.keep".text = "";
        launchd.agents.bosun = {
          enable = true;
          config = {
            ProgramArguments = [
              (lib.getExe cfg.package)
              "tick"
            ];
            StartInterval = cfg.interval;
            ProcessType = "Background";
            StandardOutPath = "${logDir}/tick.log";
            StandardErrorPath = "${logDir}/tick.log";
          };
        };
      })

      (lib.mkIf (scheduled && !isDarwin) {
        systemd.user.services.bosun = {
          Unit.Description = "bosun: one pass of agent dispatch and merging";
          Service = {
            Type = "oneshot";
            ExecStart = "${lib.getExe cfg.package} tick";
          };
        };
        systemd.user.timers.bosun = {
          Unit.Description = "bosun: run a pass every ${toString cfg.interval} seconds";
          Timer = {
            OnBootSec = "${toString cfg.interval}s";
            OnUnitActiveSec = "${toString cfg.interval}s";
          };
          Install.WantedBy = [ "timers.target" ];
        };
      })
    ]
  );
}
