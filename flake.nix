{
  description = "sniffarr";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      inherit (nixpkgs) lib;

      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];

      # The image targets, named by GOARCH.
      arches = [
        "amd64"
        "arm64"
      ];

      # Flakes are pure, so the release version reaches the build only through
      # --impure; without it the binary reads version dev, as from go build.
      releaseVersion = builtins.getEnv "VERSION";
      version = if releaseVersion == "" then "dev" else releaseVersion;
      commit = self.rev or self.dirtyRev or "unknown";
      built =
        let
          d = self.lastModifiedDate;
          s = start: len: builtins.substring start len d;
        in
        "${s 0 4}-${s 4 2}-${s 6 2}T${s 8 2}:${s 10 2}:${s 12 2}Z";

      forSystems = f: lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});

      sniffarrFor =
        pkgs: goos: goarch:
        (pkgs.buildGoModule.override { go = pkgs.go_1_27; }) {
          pname = "sniffarr";
          inherit version;
          src = lib.fileset.toSource {
            root = ./.;
            fileset = lib.fileset.unions [
              ./go.mod
              ./go.sum
              (lib.fileset.fileFilter (f: f.hasExt "go") ./.)
              ./internal
            ];
          };
          vendorHash = "sha256-4gy7eJqRq8qBJFem72rw0lqaaa4oSX+L8OroBiURxGI=";
          subPackages = [ "." ];
          env.CGO_ENABLED = "0";
          ldflags = [
            "-s"
            "-X sarak.sh/mikluko/sniffarr/internal/version.commit=${commit}"
            "-X sarak.sh/mikluko/sniffarr/internal/version.built=${built}"
          ]
          ++ lib.optional (
            releaseVersion != ""
          ) "-X sarak.sh/mikluko/sniffarr/internal/version.version=${releaseVersion}";
          # buildGoModule takes GOOS and GOARCH from its go and does not let
          # env override them; a static binary needs no cross stdenv.
          preBuild = ''
            export GOOS=${goos} GOARCH=${goarch}
          '';
          postInstall = ''
            if [ -d $out/bin/${goos}_${goarch} ]; then
              mv $out/bin/${goos}_${goarch}/* $out/bin/
              rmdir $out/bin/${goos}_${goarch}
            fi
          '';
          # CI runs the tests; the derivation only builds.
          doCheck = false;
          meta.mainProgram = "sniffarr";
        };

      imageFor =
        pkgs: goarch:
        let
          bin = sniffarrFor pkgs "linux" goarch;
        in
        pkgs.dockerTools.streamLayeredImage {
          name = "sarak.sh/mikluko/sniffarr";
          tag = version;
          architecture = goarch;
          # The binary references tzdata itself, through the zoneinfo path
          # nixpkgs patches into Go.
          contents = [
            (pkgs.buildEnv {
              name = "sniffarr-root";
              paths = [
                pkgs.cacert
                (pkgs.dockerTools.fakeNss.override {
                  extraPasswdLines = [ "nonroot:x:65532:65532:nonroot:/home/nonroot:/sbin/nologin" ];
                  extraGroupLines = [ "nonroot:x:65532:" ];
                })
              ];
              pathsToLink = [ "/etc" ];
            })
          ];
          fakeRootCommands = ''
            mkdir -p home/nonroot
            chown 65532:65532 home/nonroot
          '';
          enableFakechroot = false;
          config = {
            Entrypoint = [ (lib.getExe bin) ];
            User = "65532:65532";
            WorkingDir = "/home/nonroot";
            ExposedPorts = {
              "8080/tcp" = { };
              "42069/tcp" = { };
              "42069/udp" = { };
            };
            Labels = {
              "org.opencontainers.image.source" = "https://sarak.sh/mikluko/sniffarr";
              "org.opencontainers.image.revision" = commit;
              "org.opencontainers.image.version" = version;
            };
          };
        };
    in
    {
      packages = forSystems (
        pkgs:
        {
          default = sniffarrFor pkgs pkgs.go_1_27.GOOS pkgs.go_1_27.GOARCH;
        }
        // lib.optionalAttrs pkgs.stdenv.isLinux (
          lib.listToAttrs (map (goarch: lib.nameValuePair "image-${goarch}" (imageFor pkgs goarch)) arches)
        )
      );

      devShells = forSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go_1_27
            pkgs.crane
          ];
        };
      });
    };
}
