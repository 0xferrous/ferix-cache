let
  lib = rec {
    mkEnableOption = description: { _type = "enable"; inherit description; };
    mkOption = args: args;
    mkIf = condition: value: if condition then value else { };
    types.str = "string";
    types.path = "path";
    makeBinPath = paths: builtins.concatStringsSep ":" paths;
    escapeShellArg = value: "'${builtins.replaceStrings ["'"] ["'\\''"] value}'";
  };
  pkgs = {
    nix = "/nix/store/nix"; curl = "/nix/store/curl"; coreutils = "/nix/store/coreutils";
    writeShellScript = name: text: { inherit name text; };
  };
  config.services.ferix-cache-client = {
    enable = true;
    url = "https://ferix.example";
    uploadTokenFile = "/run/secrets/ferix-token";
  };
  module = import ../nixos/module.nix { inherit config lib pkgs; };
  result = module.config;
in
assert module.options.services.ferix-cache-client.enable._type == "enable";
assert result.nix.settings.post-build-hook.name == "ferix-post-build";
assert builtins.match ".*https://ferix.example.*" result.nix.settings.post-build-hook.text != null;
assert builtins.match ".*/run/secrets/ferix-token.*" result.nix.settings.post-build-hook.text != null;
true
