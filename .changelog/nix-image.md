### Changed

- The image is built by the Nix flake, `nix build .#image-amd64` or `.#image-arm64`, and the Dockerfile is removed; the image has no `/sniffarr`, its entrypoint is the binary under `/nix/store`, and the chart's containers run the entrypoint. The user 65532 and the ports stay.
