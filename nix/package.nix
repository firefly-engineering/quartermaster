# One derivation per tool, built from one go.mod and so one vendorHash: `pname` picks the tool.
# Each tool's source is only its own directory, the shared internal/ and the skills package (the
# worklog embeds the skill; bosun reads its tier list), so a change to one tool does not rebuild
# the other.
{
  lib,
  buildGoModule,
  go,
  pname ? "worklog",
}:
let
  tools = {
    worklog = {
      description = "The worklog note and its agent dispatch, as an MCP server";
      sources = [
        ../worklog
        ../skills
      ];
    };
    bosun = {
      description = "Feeds agents and merges on a timer, one pass at a time";
      sources = [
        ../bosun
        ../skills
      ];
    };
  };
  tool = tools.${pname};
in
(buildGoModule.override { inherit go; }) (finalAttrs: {
  inherit pname;
  version = "0.0.0";

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions (
      [
        ../go.mod
        ../go.sum
        ../internal
      ]
      ++ tool.sources
    );
  };

  # Shared by every tool: update it when go.mod or go.sum change. A vendor directory holds only
  # the packages a build imports, so it would differ per tool; proxyVendor hashes the module
  # download instead, which is the same for both.
  proxyVendor = true;
  vendorHash = "sha256-gu6/069aPdjxHvdazDSEIXbfszs+vE32AQ75GQ88hZY=";
  subPackages = [ "${pname}/cmd/${pname}" ];
  # CI's `just check` runs every package's tests, with -race; testing again here only slows the build.
  doCheck = false;
  env.CGO_ENABLED = "0";
  ldflags = [
    "-s"
    "-w"
    "-X main.version=${finalAttrs.version}"
  ];

  meta = {
    inherit (tool) description;
    homepage = "https://github.com/firefly-engineering/quartermaster";
    license = lib.licenses.mit;
    mainProgram = pname;
  };
})
