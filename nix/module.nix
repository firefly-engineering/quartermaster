# programs.quartermaster.worklog for home-manager (spec §10.1): the worklog binary, and
# `settings` projected into quartermaster/worklog.toml. Installing the skill and registering the
# MCP server are left to the user's own setup.
{ packages }:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.programs.quartermaster.worklog;
  toml = pkgs.formats.toml { };
  # The wake file of a paced bosun beside this worklog; a value set in `settings` wins.
  settings = lib.recursiveUpdate (lib.optionalAttrs (cfg.wakeFile != null) {
    bosun.wake = cfg.wakeFile;
  }) cfg.settings;
in
{
  options.programs.quartermaster.worklog = {
    enable = lib.mkEnableOption "worklog";

    package = lib.mkOption {
      type = lib.types.package;
      default = packages.${pkgs.stdenv.hostPlatform.system}.worklog;
      defaultText = lib.literalMD "worklog, from this flake";
      description = "The worklog binary.";
    };

    settings = lib.mkOption {
      inherit (toml) type;
      default = { };
      example = lib.literalExpression ''
        {
          vault.repo = "~/src/github.com/sigma/worklog";
          projects.root = "~/src/github.com";
          # Optional: an override for a project off the convention.
          projects."arbora-partners/IaC".workspace = "infra";
        }
      '';
      description = "worklog.toml, key for key (spec §3).";
    };

    wakeFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      internal = true;
      description = "`[bosun] wake`, set by bosun's module when it is paced.";
    };
  };

  config = lib.mkIf cfg.enable {
    home.packages = [ cfg.package ];
    xdg.configFile."quartermaster/worklog.toml" = lib.mkIf (cfg.settings != { }) {
      source =
        let
          raw = toml.generate "worklog.toml" settings;
        in
        pkgs.runCommand "worklog.toml" { } ''
          # Give the loader a home directory so `~` in paths expands as on the host.
          # The build sees none of the host's files, so no identity's gh login.
          HOME="$TMPDIR" "${lib.getExe cfg.package}" config check --file-only --config "${raw}"
          cp "${raw}" "$out"
        '';
    };
  };
}
