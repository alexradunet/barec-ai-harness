# barec for Nix: pkgs.callPackage ./package.nix { }. Built from this folder, with every test run.
# It finds `bash` on the PATH of whoever starts it, like any other build.
{
  lib,
  buildGoModule,
  bash,
  git,
}:
let
  # The version lives in one place, cmd/barec/version.go.
  versionLine =
    lib.findFirst (lib.hasPrefix "const barecVersion = ") (throw "no barecVersion in cmd/barec/version.go")
      (lib.splitString "\n" (builtins.readFile ./cmd/barec/version.go));
in
buildGoModule {
  pname = "barec";
  version = builtins.elemAt (lib.splitString "\"" versionLine) 1;

  src = lib.fileset.toSource {
    root = ./.;
    fileset = lib.fileset.unions [
      ./go.mod
      ./go.sum
      ./embed.go
      ./install.sh
      ./prompt.md
      ./cmd
      ./skills
      ./tests
      ./fuzz
    ];
  };

  # The hash of the modules go.sum names: `nix build` says the new one when go.mod changes.
  vendorHash = "sha256-YTKAOsEQcLgQtaLnXdNXnN55UiV2VTVBpdf6Y9cyhg0=";

  subPackages = [ "cmd/barec" ];
  # No C: the binary is static.
  env.CGO_ENABLED = 0;
  ldflags = [
    "-s"
    "-w"
  ];

  nativeCheckInputs = [
    bash
    git
  ];

  meta = {
    description = "An agent for any OpenAI-compatible model: one small Go program that gives the model a shell";
    homepage = "https://github.com/alexradunet/barec-ai-harness";
    license = lib.licenses.mit;
    mainProgram = "barec";
    platforms = lib.platforms.unix;
  };
}
