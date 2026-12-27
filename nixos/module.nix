{ config, lib, pkgs, ... }:
let
  cfg = config.services.ferix-cache-client;
  hook = pkgs.writeShellScript "ferix-post-build" ''
    set -eu
    export PATH=${lib.makeBinPath [ pkgs.nix pkgs.curl pkgs.coreutils ]}:$PATH
    export FERIX_URL=${lib.escapeShellArg cfg.url}
    export FERIX_UPLOAD_TOKEN=$(cat ${lib.escapeShellArg (toString cfg.uploadTokenFile)})
    exec ${./../hooks/ferix-post-build}
  '';
in {
  options.services.ferix-cache-client = {
    enable = lib.mkEnableOption "publishing local Nix build outputs to Ferix";
    url = lib.mkOption { type = lib.types.str; example = "https://cache.example"; description = "Ferix base URL."; };
    uploadTokenFile = lib.mkOption { type = lib.types.path; default = "/run/secrets/ferix-upload-token"; description = "Root-readable file containing the Ferix upload bearer token."; };
  };

  config = lib.mkIf cfg.enable {
    nix.settings.post-build-hook = hook;
  };
}
