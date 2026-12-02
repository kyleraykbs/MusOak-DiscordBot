{
  description = "MusOak Discord bot: a room per voice channel, songs queued by anyone";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-parts.url = "github:hercules-ci/flake-parts";
    # The server the bot is a client of, and the musoakd the tests run their
    # contract against.
    musoak.url = "github:kyleraykbs/MusOak";
  };

  outputs = inputs@{ self, flake-parts, ... }:
    flake-parts.lib.mkFlake { inherit inputs; } {
      systems = [ "x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin" ];

      flake.nixosModules = {
        musoak-discord-bot =
          { config, lib, pkgs, ... }:
          import ./nix/module.nix {
            inherit config lib pkgs;
            defaultPackage = self.packages.${pkgs.stdenv.hostPlatform.system}.musoak-discord-bot;
          };
        default = self.nixosModules.musoak-discord-bot;
      };

      perSystem = { pkgs, system, inputs', ... }:
        let
          inherit (pkgs) lib;

          # The binary, then wrapped with the ffmpeg it pipes songs through:
          # `nix run` needs no environment at all.
          unwrapped = pkgs.buildGoModule {
            pname = "musoak-discord-bot";
            version = "0.1.0";
            src = ./.;
            vendorHash = "sha256-bkEAsaaTX5yEmAEKubF8Y+vdsvTHCrZZSHEOW4s+r4w=";
            # Pure Go: no cgo means no C toolchain, and the Discord gateway
            # behaves the same on every platform.
            env.CGO_ENABLED = 0;
            # The suites run against vendored modules, so the sandbox needs no
            # network. ffmpeg is what the voice tests transcode with, and the
            # link contract test spawns a real musoakd.
            nativeCheckInputs = [ pkgs.ffmpeg ];
            preCheck = ''
              export MUSOAKD=${inputs'.musoak.packages.musoakd}/bin/musoakd
            '';
            checkPhase = ''
              runHook preCheck
              go test ./...
              runHook postCheck
            '';
            meta = with lib; {
              description = "MusOak Discord bot: rooms per voice channels, songs for everyone";
              license = licenses.gpl2Only;
              mainProgram = "musoak-discord-bot";
            };
          };

          # The voice leg: Discord's voice gateway, UDP and DAVE (with davey),
          # fed Opus frames by the bot over a pipe.
          musoak-voice = pkgs.rustPlatform.buildRustPackage {
            pname = "musoak-voice";
            version = "0.1.0";
            src = ./voice;
            cargoLock.lockFile = ./voice/Cargo.lock;
            meta = with lib; {
              description = "The MusOak Discord bot's voice connection";
              license = licenses.gpl2Only;
              mainProgram = "musoak-voice";
            };
          };

          musoak-discord-bot = pkgs.runCommand "musoak-discord-bot-0.1.0"
            { nativeBuildInputs = [ pkgs.makeWrapper ]; } ''
            mkdir -p $out/bin
            cp ${unwrapped}/bin/musoak-discord-bot $out/bin/
            chmod +w $out/bin/musoak-discord-bot
            wrapProgram $out/bin/musoak-discord-bot \
              --prefix PATH : ${lib.makeBinPath [ pkgs.ffmpeg musoak-voice ]}
          '';
        in
        {
          packages = {
            default = musoak-discord-bot;
            inherit musoak-discord-bot musoak-voice;
          };

          apps.default = {
            type = "app";
            program = "${musoak-discord-bot}/bin/musoak-discord-bot";
          };

          devShells.default = pkgs.mkShell {
            packages = [
              pkgs.go
              pkgs.gopls
              pkgs.gotools
              pkgs.ffmpeg
              # The voice leg (voice/).
              pkgs.cargo
              pkgs.rustc
              pkgs.clippy
              pkgs.rustfmt
              # The tests spawn a real musoakd; in here it is on PATH under
              # the name they look for.
              inputs'.musoak.packages.musoakd
            ];
            shellHook = ''
              echo "musoak-discord-bot: go build ./... && go test ./..., then nix flake check"
            '';
          };

          checks = {
            # Building the package runs both suites (see checkPhase above):
            # checks.build is the wrapped result, checks.tests the same tests
            # under the name a reader expects.
            build = musoak-discord-bot;
            tests = unwrapped;
            voice = musoak-voice;
          };

          formatter = pkgs.nixfmt;
        };
    };
}
