#!/usr/bin/env python3
"""Print known answers for the RDP licensing keys, MAC and RC4.

An implementation of MS-RDPELE 5.1.2 (licensing encryption and MAC salt
keys), 5.1.3 (RC4 encryption) and 5.1.5 (MAC) written from the
specification's formulas, independent of protocol/lic. The values it
prints are the literals in TestLicensingKnownAnswers
(protocol/lic/crypto_test.go). The section 4 examples of MS-RDPELE
v20240423 cannot serve instead: their randoms, pre-master secret and
challenge come from different captures and do not derive each other.

Needs only the Python 3 standard library. Rerun from the repository root:

    python3 -B scripts/licensing-kat.py
"""
import hashlib
import struct


def salted_hash(secret, label, first_random, second_random):
    """SaltedHash: MD5(S + SHA-1(I + S + random + random))."""
    inner = hashlib.sha1(label + secret + first_random + second_random)
    return hashlib.md5(secret + inner.digest()).digest()


def rc4(key, data):
    """RC4 keystream applied to data."""
    state = list(range(256))
    j = 0
    for i in range(256):
        j = (j + state[i] + key[i % len(key)]) % 256
        state[i], state[j] = state[j], state[i]
    i = j = 0
    out = bytearray()
    for byte in data:
        i = (i + 1) % 256
        j = (j + state[i]) % 256
        state[i], state[j] = state[j], state[i]
        out.append(byte ^ state[(state[i] + state[j]) % 256])
    return bytes(out)


def main():
    """Derive the keys for fixed inputs and print the known answers."""
    pre_master = bytes(range(0x00, 0x30))
    client_random = bytes(range(0x40, 0x60))
    server_random = bytes(range(0x80, 0xA0))
    labels = (b"A", b"BB", b"CCC")
    master = b"".join(
        salted_hash(pre_master, label, client_random, server_random) for label in labels
    )
    session_blob = b"".join(
        salted_hash(master, label, server_random, client_random) for label in labels
    )
    mac_salt_key = session_blob[:16]
    encryption_key = hashlib.md5(session_blob[16:32] + client_random + server_random).digest()
    data = "TEST\0".encode("utf-16-le")
    sha = hashlib.sha1(
        mac_salt_key + b"\x36" * 40 + struct.pack("<I", len(data)) + data
    ).digest()
    mac = hashlib.md5(mac_salt_key + b"\x5c" * 48 + sha).digest()
    print("MAC salt key:  ", mac_salt_key.hex())
    print("encryption key:", encryption_key.hex())
    print("MAC of data:   ", mac.hex())
    print("RC4 of data:   ", rc4(encryption_key, data).hex())


if __name__ == "__main__":
    main()
