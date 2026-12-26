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

      # The release commit writes VERSION; a pre-release build overwrites it
      # in the checkout and stages it, so the flake reads the uncommitted value.
      version = lib.trim (builtins.readFile ./VERSION);
      commit = self.rev or self.dirtyRev or "unknown";
      built =
        let
          d = self.lastModifiedDate;
          s = start: len: builtins.substring start len d;
        in
        "${s 0 4}-${s 4 2}-${s 6 2}T${s 8 2}:${s 10 2}:${s 12 2}Z";

      forSystems = f: lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});

      # nixpkgs does not ship go 1.27.5, whose standard library fixes
      # govulncheck asks for.
      goFor =
        pkgs:
        pkgs.go_1_27.overrideAttrs (_: rec {
          version = "1.27.5";
          src = pkgs.fetchurl {
            url = "https://go.dev/dl/go${version}.src.tar.gz";
            sha256 = "0ya7ndcjmnws8zf4rz9s30bg6dl9pyx061vgf1r1lsv6d73bmf3j";
          };
        });

      sniffarrFor =
        pkgs: goos: goarch:
        (pkgs.buildGoModule.override { go = goFor pkgs; }) {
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
          vendorHash = "sha256-hMVj6j95lOxhA/x5APNsFWNR7R5i5CEvQMQVf3tiwE0=";
          subPackages = [ "." ];
          env.CGO_ENABLED = "0";
          ldflags = [
            "-s"
            "-X sarak.sh/mikluko/libarr/version.commit=${commit}"
            "-X sarak.sh/mikluko/libarr/version.built=${built}"
            "-X sarak.sh/mikluko/libarr/version.version=${version}"
          ];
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
          lib.listToAttrs (
            lib.concatMap (goarch: [
              (lib.nameValuePair "image-${goarch}" (imageFor pkgs goarch))
              (lib.nameValuePair "linux-${goarch}" (sniffarrFor pkgs "linux" goarch))
            ]) arches
          )
        )
      );

      devShells = forSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            (goFor pkgs)
            pkgs.crane
            pkgs.kubernetes-helm
            pkgs.nfpm
            pkgs.jq
          ];
        };
      });
    };
}
