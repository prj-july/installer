#!/usr/bin/env python3
"""Tests for read_partitions.py on sparse images.  Run: python3 test_read_partitions.py"""
import os
import struct
import subprocess
import sys
import tempfile
import unittest
import zlib

READER = os.path.join(os.path.dirname(os.path.abspath(__file__)), "read_partitions.py")
SECTORS = 15269888
MIB = 2048  # sectors

# name, first sector, sectors.  /data moves by 256 MiB between the two layouts.
# That the difference sits in CAC (/cache) is inferred, and nothing depends on it.
HEAD = [("LNX", 76544, 8 * MIB), ("APP", 92928, 1280 * MIB), ("JUN", 2714368, 16 * MIB),
        ("PER", 2747136, 4 * MIB), ("SLN", 2755328, 8 * MIB), ("SAP", 2771712, 1280 * MIB)]
LATE_DATA = HEAD + [("CAC", 5393152, 1280 * MIB), ("UDA", 8039680, 7229952)]
EARLY_DATA = HEAD + [("CAC", 5393152, 1024 * MIB), ("UDA", 7515392, 7754240)]
TAIL = [("GPT", 15269632, 256)]


def gpt(parts, lba, entries_lba):
    entries = b"".join(
        b"\x01" * 16 + bytes([i]) * 16 + struct.pack("<QQQ", first, first + count - 1, 0)
        + name.encode("utf-16-le").ljust(72, b"\0")
        for i, (name, first, count) in enumerate(parts, 1)).ljust(128 * 128, b"\0")

    def header(crc):
        return struct.pack("<8sIIII4Q16sQIII", b"EFI PART", 0x10000, 92, crc, 0, lba,
                           SECTORS - lba, 34, SECTORS - 34, b"\x02" * 16, entries_lba,
                           128, 128, zlib.crc32(entries))
    return header(zlib.crc32(header(0))), entries


def superblock(count, group=0):
    block = bytearray(1024)
    struct.pack_into("<I", block, 0x04, count // 8)
    struct.pack_into("<I", block, 0x18, 2)
    struct.pack_into("<H", block, 0x38, 0xEF53)
    struct.pack_into("<H", block, 0x5A, group)
    return bytes(block)


class ReadPartitions(unittest.TestCase):
    def setUp(self):
        self.image = tempfile.NamedTemporaryFile()
        self.image.truncate(SECTORS * 512)

    def tearDown(self):
        self.image.close()

    def put(self, sector, data, extra=0):
        self.image.seek(sector * 512 + extra)
        self.image.write(data)

    def table(self, parts, primary=False):
        lba, entries_lba = (1, 2) if primary else (SECTORS - 1, SECTORS - 33)
        header, entries = gpt(parts, lba, entries_lba)
        self.put(lba, header)
        self.put(entries_lba, entries)

    def filesystems(self, parts):
        for name, first, count in parts:
            if name in ("APP", "SAP", "UDA"):
                self.put(first, superblock(count), 1024)
                for group in (1, 3):
                    self.put(first, superblock(count, group), group * 32768 * 4096)

    def oven(self, parts):
        self.table(parts + TAIL)
        self.filesystems(parts)

    def read(self):
        self.image.flush()
        return subprocess.run([sys.executable, READER, self.image.name],
                              capture_output=True, text=True)

    def assertFound(self, uda, state="ext4"):
        result = self.read()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.splitlines(), [
            "LNX 76544 16384 raw", "APP 92928 2621440 ext4", "SLN 2755328 16384 raw",
            "SAP 2771712 2621440 ext4", "UDA %d %d %s" % (uda + (state,))])

    def assertRefused(self, reason):
        result = self.read()
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, "")
        self.assertIn(reason, result.stderr)

    def test_late_data(self):
        self.oven(LATE_DATA)
        self.assertFound((8039680, 7229952))

    def test_early_data(self):
        self.oven(EARLY_DATA)
        self.assertFound((7515392, 7754240))

    def test_primary_table_only(self):
        self.filesystems(EARLY_DATA)
        self.table(EARLY_DATA + TAIL, primary=True)
        self.assertFound((7515392, 7754240))

    def test_damaged_primary_uses_backup(self):
        self.oven(EARLY_DATA)
        self.table(LATE_DATA + TAIL, primary=True)
        self.put(2, b"damaged")
        self.assertFound((7515392, 7754240))

    def test_copies_disagree(self):
        self.oven(EARLY_DATA)
        self.table(LATE_DATA + TAIL, primary=True)
        self.filesystems(LATE_DATA)
        self.assertRefused("disagree")

    def test_no_table(self):
        self.filesystems(LATE_DATA)
        self.assertRefused("no intact partition table")

    def test_dead_chip(self):
        self.image.truncate(0)
        self.image.write((b"ER18" * 128) * 4096)
        self.image.flush()
        self.assertRefused("storage chip has probably failed")

    def test_damaged_header(self):
        self.oven(LATE_DATA)
        self.put(SECTORS - 1, b"\xff", 40)
        self.assertRefused("no intact partition table")

    def test_damaged_entries(self):
        self.oven(LATE_DATA)
        self.put(SECTORS - 33, b"\xff", 32)
        self.assertRefused("no intact partition table")

    def test_missing_partition(self):
        self.oven([part for part in LATE_DATA if part[0] != "SLN"])
        self.assertRefused("SLN 0 times")

    def test_duplicate_partition(self):
        self.oven(LATE_DATA + [("UDA", 7515392, 8)])
        self.assertRefused("UDA 2 times")

    def test_outside_disk(self):
        self.oven(HEAD + [("UDA", 8039680, SECTORS)])
        self.assertRefused("not inside the disk")

    def test_overlap(self):
        self.oven(HEAD + [("UDA", 5393151, 7754240)])
        self.assertRefused("SAP and UDA overlap")

    def test_wrong_offset_lands_on_a_backup_superblock(self):
        # What the fixed offset did: 256 MiB into /data, where group 3's copy
        # sits exactly where group 1's would be.
        self.table(LATE_DATA + TAIL)
        self.filesystems(EARLY_DATA)
        self.assertRefused("no ext4 filesystem starts at UDA")

    def test_filesystem_larger_than_partition(self):
        self.oven(EARLY_DATA)
        self.put(7515392, superblock(7754240 + 8), 1024)
        self.assertRefused("but the partition is only")

    def test_data_superblock_damaged(self):
        self.oven(EARLY_DATA)
        self.put(7515392, b"\0" * 1024, 1024)
        self.assertFound((7515392, 7754240), "repair")

    def test_system_superblock_damaged(self):
        self.oven(EARLY_DATA)
        self.put(92928, b"\0" * 1024, 1024)
        self.assertRefused("no ext4 filesystem starts at APP")


if __name__ == "__main__":
    unittest.main()
