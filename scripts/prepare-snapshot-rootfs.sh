#!/usr/bin/env bash
# Build a new snapshot donor image from the trusted Hypercore squashfs rootfs.
set -euo pipefail
if [[ $# != 3 || $EUID != 0 ]]; then
    echo "usage: sudo $0 SOURCE_SQUASHFS NEW_SQUASHFS STATIC_RESTORE_HELPER" >&2
    exit 2
fi
source_image=$(realpath -e -- "$1")
helper=$(realpath -e -- "$3")
[[ -f $helper && -x $helper ]]
dest_dir=$(realpath -e -- "$(dirname -- "$2")")
dest="$dest_dir/$(basename -- "$2")"
if [[ -e $dest || -L $dest ]]; then
    echo "destination must be a new file" >&2
    exit 1
fi
stage=$(mktemp -d -- "$dest_dir/.snapshot-rootfs.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
root="$stage/image"
unsquashfs -no-progress -d "$root" "$source_image" >/dev/null
# Refuse layouts where modifying an extracted directory would follow a
# symlink outside the image, including absolute links in unusual images.
for dir in etc var var/lib var/lib/dbus var/lib/systemd etc/ssh etc/systemd etc/systemd/system etc/systemd/system/firecracker.target.wants; do
    path="$root/$dir"
    if [[ -L $path || ( -e $path && ! -d $path ) ]]; then
        echo "unsupported directory layout at $dir" >&2
        exit 1
    fi
done
shopt -s nullglob
host_keys=("$root"/etc/ssh/ssh_host_*_key)
if (( ${#host_keys[@]} )); then
    echo "donor image contains SSH host private keys" >&2
    exit 1
fi
rm -f -- "$root/etc/machine-id" "$root/var/lib/systemd/random-seed"
install -m 0444 /dev/null "$root/etc/machine-id"
if [[ -d $root/var/lib/dbus ]]; then
    rm -f -- "$root/var/lib/dbus/machine-id"
    ln -s /etc/machine-id "$root/var/lib/dbus/machine-id"
fi
# Use private files under /etc to avoid following distribution /usr links.
helper_path="$root/etc/hypercore-restore-init"
unit_dir="$root/etc/systemd/system"
unit_name=hypercore-restore-init.service
mkdir -p -- "$unit_dir/firecracker.target.wants"
for entry in "$helper_path" "$unit_dir/$unit_name" "$unit_dir/firecracker.target.wants/$unit_name"; do
    [[ ! -e $entry && ! -L $entry ]]
done
install -m 0500 -- "$helper" "$helper_path"
cat > "$unit_dir/$unit_name" <<'UNIT'
[Unit]
Description=Prepare a restored workload volume and guest clock
Before=firecracker.target

[Service]
Type=simple
ExecStart=/etc/hypercore-restore-init
NoNewPrivileges=yes
CapabilityBoundingSet=CAP_SYS_TIME CAP_SYS_ADMIN
Restart=no
UNIT
ln -s "../$unit_name" "$unit_dir/firecracker.target.wants/$unit_name"
mksquashfs "$root" "$stage/donor.squashfs" -noappend -no-progress >/dev/null
chmod 0444 "$stage/donor.squashfs"
ln -- "$stage/donor.squashfs" "$dest"
sha256sum -- "$dest"
