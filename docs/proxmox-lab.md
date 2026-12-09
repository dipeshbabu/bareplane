# Proxmox provider lab

The `Proxmox provider lab VM` CI job exercises Bareplane's guarded provider
workflow against a real Proxmox VE 9 API. It runs only on a disposable GitHub
runner and stops if it runs anywhere else.

## What it builds

1. Boots a Debian 13 cloud image, checked against Debian's published SHA512,
   as a nested-KVM guest. The guest has 4 vCPUs and 10 GiB of memory.
   Its SSH and API ports are forwarded to the runner's loopback address only,
   and its SSH host key is generated and pinned before first contact.
2. Installs Proxmox VE 9 from the official no-subscription repository,
   verified with the Proxmox archive keyring and its published SHA256.
3. Adds an isolated `vmbr0` bridge, lets the `local` datastore hold imported
   images, and imports the same verified cloud image.
4. Creates an unrelated guest (`9000`) that Bareplane does not own, and an
   API token.
5. Trusts the lab's own CA on the runner. Bareplane has no insecure TLS
   bypass and validates the real certificate.

## What it proves

Bareplane drives one owned guest (1 vCPU, 1 GiB, 10 GiB) through the real
workflow:

- `validate`, `doctor` and `render`;
- `terraform plan`, which writes the attested saved plan;
- `terraform apply --approve <cluster>`, which creates exactly one owned
  guest, running;
- replaying the consumed plan, which is refused;
- a new `terraform plan`, which reports no changes;
- native discovery, through `bareplane plan`.

The unrelated guest's configuration must be byte-identical before and after.

## What it does not prove

This is a single-node provider lab. It is not the four-node Kubernetes,
recovery and release certification #155 asks for, which needs a properly
sized real lab. It also says nothing about GPU PCI passthrough (#75). The job
prints the Proxmox version and whether nested KVM reached the Proxmox guest.
