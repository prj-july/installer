#!/usr/bin/env python3
"""Find the partitions the installer writes to, from the oven's own GPT.

    read_partitions.py DEVICE

Ovens left the factory with more than one eMMC layout (/data starts 256 MiB
earlier on some), so the positions cannot be hard-coded.  DEVICE can also be a
full backup image.  Everything here is read-only.  On success it prints one line per
partition, in sectors:

    NAME FIRST COUNT STATE

STATE is "raw" for the boot partitions, "ext4" for a filesystem whose
superblock is intact, or "repair" when only its first backup superblock is.
Anything that cannot be verified is an error, so the caller can stop before
its first write.
"""
import os
import struct
import sys
import zlib

SECTOR = 512
RAW = ("LNX", "SLN")
EXT4 = ("APP", "SAP", "UDA")
# deploy_onoven.sh runs e2fsck on these when they do not mount.
REPAIRABLE = ("SAP", "UDA")


class LayoutError(Exception):
    pass


def read_at(disk, offset, length):
    disk.seek(offset)
    data = disk.read(length)
    if len(data) != length:
        raise LayoutError("could not read %d bytes at offset %d" % (length, offset))
    return data


def read_table(disk, sectors, lba):
    """Return {name: [(first, last), ...]} for the GPT header at lba, or None.

    These are the checks the oven's own kernel makes (is_gpt_valid), so a table
    that boots the oven passes and a damaged one does not.
    """
    header = read_at(disk, lba * SECTOR, SECTOR)
    if header[:8] != b"EFI PART":
        return None
    header_size, header_crc = struct.unpack_from("<II", header, 12)
    my_lba, _, first_usable, last_usable = struct.unpack_from("<4Q", header, 24)
    entries_lba, count, entry_size, entries_crc = struct.unpack_from("<QIII", header, 72)
    if not 92 <= header_size <= SECTOR:
        return None
    blanked = header[:16] + b"\0" * 4 + header[20:header_size]
    if zlib.crc32(blanked) != header_crc or my_lba != lba:
        return None
    if not first_usable <= last_usable < sectors:
        return None
    if entry_size != 128 or not 0 < count <= 1024:
        return None
    if entries_lba * SECTOR + count * entry_size > sectors * SECTOR:
        return None
    entries = read_at(disk, entries_lba * SECTOR, count * entry_size)
    if zlib.crc32(entries) != entries_crc:
        return None

    table = {}
    for i in range(0, len(entries), entry_size):
        entry = entries[i:i + entry_size]
        if entry[:16] == b"\0" * 16:
            continue
        first, last = struct.unpack_from("<QQ", entry, 32)
        name = entry[56:128].decode("utf-16-le", "replace").split("\0")[0].strip()
        table.setdefault(name, []).append((first, last))
    return table


def locate(table, sectors):
    """Return {name: (first, count)}: each needed partition once, on the disk, apart."""
    found = {}
    for name in RAW + EXT4:
        spans = table.get(name, [])
        if len(spans) != 1:
            raise LayoutError("the partition table lists %s %d times, expected once"
                              % (name, len(spans)))
        first, last = spans[0]
        if not 0 < first <= last < sectors:
            raise LayoutError("%s (sectors %d to %d) is not inside the disk"
                              % (name, first, last))
        found[name] = (first, last - first + 1)
    ordered = sorted((first, first + count, name) for name, (first, count) in found.items())
    for (_, end, name), (first, _, following) in zip(ordered, ordered[1:]):
        if first < end:
            raise LayoutError("%s and %s overlap" % (name, following))
    return found


def ext4_size(superblock, groups):
    """Return the filesystem size in bytes, or None if this is not its superblock.

    groups are the accepted values of s_block_group_nr, the block group a copy
    says it belongs to.  It tells a filesystem's own superblock from a backup
    copy that happens to sit where a wrong offset points.
    """
    if struct.unpack_from("<H", superblock, 0x38)[0] != 0xEF53:
        return None
    if struct.unpack_from("<H", superblock, 0x5A)[0] not in groups:
        return None
    blocks = struct.unpack_from("<I", superblock, 0x04)[0]
    log_block_size = struct.unpack_from("<I", superblock, 0x18)[0]
    if log_block_size > 6:
        return None
    if struct.unpack_from("<I", superblock, 0x60)[0] & 0x80:  # INCOMPAT_64BIT
        blocks |= struct.unpack_from("<I", superblock, 0x150)[0] << 32
    return blocks << (10 + log_block_size)


def check_ext4(disk, name, first, count):
    start, length = first * SECTOR, count * SECTOR
    state = "ext4"
    size = ext4_size(read_at(disk, start + 1024, 1024), (0,))
    if size is None and name in REPAIRABLE and length > (32768 + 1) * 4096:
        # First backup superblock with 4 KiB blocks; old tools leave its group at 0.
        state = "repair"
        size = ext4_size(read_at(disk, start + 32768 * 4096, 1024), (0, 1))
    if not size:
        raise LayoutError("no ext4 filesystem starts at %s (sector %d)" % (name, first))
    if size > length:
        raise LayoutError("the filesystem in %s is %d bytes but the partition is only %d"
                          % (name, size, length))
    return state


def same_everywhere(disk, sectors):
    """A dead eMMC controller answers every read with the same sector.

    Zeros do not count: large parts of a working disk are empty.
    """
    step = max(1, (sectors - 1) // 63)
    seen = {read_at(disk, lba * SECTOR, SECTOR)
            for lba in [*range(0, sectors, step), sectors - 1]}
    return len(seen) == 1 and any(seen.pop())


def main():
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    try:
        with open(sys.argv[1], "rb") as disk:
            sectors = disk.seek(0, os.SEEK_END) // SECTOR
            # Ovens we have seen only keep the backup table, in the last sector.
            # Prefer the primary when there is one, as the oven's kernel does.
            primary = read_table(disk, sectors, 1)
            backup = read_table(disk, sectors, sectors - 1)
            if primary is None and backup is None:
                if same_everywhere(disk, sectors):
                    raise LayoutError("no partition table: the disk returns the same data "
                                      "everywhere, so its storage chip has probably failed")
                raise LayoutError("no intact partition table on the disk")
            found = locate(primary or backup, sectors)
            if primary and backup and locate(backup, sectors) != found:
                raise LayoutError("the two copies of the partition table disagree")
            lines = []
            for name, (first, count) in sorted(found.items(), key=lambda item: item[1]):
                state = "raw" if name in RAW else check_ext4(disk, name, first, count)
                lines.append("%s %d %d %s" % (name, first, count, state))
    except (LayoutError, OSError) as error:
        sys.exit("[-] %s" % error)
    print("\n".join(lines))


if __name__ == "__main__":
    main()
