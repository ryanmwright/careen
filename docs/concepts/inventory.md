# The inventory

careen knows your hosts from one place: the `fleet` output of your flake. There is no careen
config file and no database. Change the flake and careen sees the change.

## The `fleet` output

`fleet` is an attribute set: one entry per host, named after the host.

```nix
fleet = {
  web1 = { kind = "nixos"; address = "10.0.0.20"; user = "admin"; tags = [ "web" ]; /* ... */ };
  db1  = { kind = "nixos"; address = "10.0.0.21"; user = "admin"; tags = [ "db" ];  /* ... */ };
};
```

Every field is described in [Inventory fields](../reference/inventory-fields.md).

### Generating it from your hosts

Keeping the entry next to each host's configuration is easier than maintaining a separate list.
Declare a `fleet` option in a NixOS module, set it on each host, and build `fleet` from every
configuration that enables it:

```nix title="modules/fleet.nix"
{ self, lib, ... }:
{
  # in each host: fleet = { enable = true; address = "10.0.0.20"; tags = [ "web" ]; };
  flake.nixosModules.fleet = { lib, ... }: {
    options.fleet = {
      enable = lib.mkEnableOption "managing this host with careen";
      address = lib.mkOption { type = lib.types.str; };
      user = lib.mkOption { type = lib.types.str; default = "admin"; };
      tags = lib.mkOption { type = lib.types.listOf lib.types.str; default = [ ]; };
      rebootPolicy = lib.mkOption { type = lib.types.enum [ "auto" "manual" "never" ]; default = "manual"; };
      deploy = lib.mkOption { type = lib.types.bool; default = true; };
      buildOn = lib.mkOption { type = lib.types.enum [ "local" "remote" "target" ]; default = "local"; };
      builder = lib.mkOption { type = lib.types.str; default = ""; };
      operation = lib.mkOption { type = lib.types.enum [ "switch" "boot" ]; default = "switch"; };
      provisioner = lib.mkOption { type = lib.types.enum [ "existing" "proxmox" ]; default = "existing"; };
    };
  };

  flake.fleet = lib.mapAttrs
    (_: c: { kind = "nixos"; } // builtins.removeAttrs c.config.fleet [ "enable" ])
    (lib.filterAttrs (_: c: c.config.fleet.enable) self.nixosConfigurations);
}
```

The defaults in this example are a sensible starting point; they come from your module, not
from careen.

### Evaluating it faster

Read each host without the module system's check for misspelled options, and `fleet` evaluates
several times faster on a fleet of full NixOS configurations. It takes two changes to the module
above:

```nix title="modules/fleet.nix"
  # 1. One option holding a submodule, instead of options nested under `fleet`.
  #    Hosts set it exactly as before.
  flake.nixosModules.fleet = { lib, ... }: {
    options.fleet = lib.mkOption {
      default = { };
      type = lib.types.submodule {
        options = {
          enable = lib.mkEnableOption "managing this host with careen";
          # ... the other options, unchanged
        };
      };
    };
  };

  # 2. Read each configuration with the check turned off.
  flake.fleet =
    let
      unchecked = c: (c.extendModules { modules = [ { _module.check = false; } ]; }).config;
    in
    lib.mapAttrs
      (_: config: { kind = "nixos"; } // builtins.removeAttrs config.fleet [ "enable" ])
      (lib.filterAttrs (_: config: config.fleet.enable)
        (lib.mapAttrs (_: unchecked) self.nixosConfigurations));
```

Why it helps: reading any value through a configuration's `config` first makes NixOS check that
every definition in the configuration has an option. That check merges every option NixOS
declares and creates a `pkgs` for the host, which costs far more than reading the few `fleet`
values, and it is paid for every host each time the flake's commit changes. The output is the
same either way.

What changes for misspelled options:

| Misspelling | With the check (the simple module) | Without it (this one) |
| --- | --- | --- |
| Under `fleet`, e.g. `fleet.adress` | `fleet` fails to evaluate | The same: a submodule checks its own options |
| Anywhere else, e.g. `services.opensshh` | `fleet` fails to evaluate, so every careen command fails | `fleet` loads; that host's build fails with Nix's error, in `careen deploy` or `nix flake check` |

Keep the first change if you make the second. With nested options and no check, a misspelled
`fleet` option would be ignored, and careen would act on the default until that host is next
built.

`extendModules` is there on any configuration made with `nixpkgs.lib.nixosSystem`. The same two
changes speed up a [`pve` output](../guides/provisioning-proxmox.md#the-pve-output) built from
the hosts' configurations. The [examples](../tutorials/index.md) use the simple module, which is
easier to read and quick enough for a few small hosts.

## Selecting hosts

Every command takes the same selectors:

| Flag | Selects |
| --- | --- |
| `--only a,b` | only these hosts, in this order |
| `--except x` | every host but these |
| `--tag t,u` | hosts with any of these tags |

Naming a host that isn't in the inventory is a usage error (exit 2). Actions that change hosts
also take `--all`, which means every host with `deploy = true` (for `deploy`), or every host
careen provisions (for `up`, `down` and `vm`).

`--only` also matters for safety: hosts with `rebootPolicy = "manual"` are only rebooted when
named with it. See [Reboot policy](reboot-policy.md).

## Caching

Evaluating `fleet` means evaluating every host's NixOS configuration, which takes seconds (less
with [the faster module](#evaluating-it-faster)). careen caches the result per locked flake URL
in `~/.cache/careen/inventory/`, so a repeated command against the same commit doesn't evaluate
again. A directory that isn't a Git repository (a `path:` reference) has no commit, so it is
cached by the hash of its content and evaluated again whenever a file in it changes. A Git working
tree with uncommitted changes is never cached. careen also keeps the fleet it loaded last for each
flake reference; the TUI shows it on start, while the flake is fetched and evaluated again.

Actions that change hosts, and `status`, ask Nix to re-fetch the flake first (`--refresh`), so
they always use the head of the branch rather than a copy Nix fetched up to an hour ago.
