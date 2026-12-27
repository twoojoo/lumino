# Verifying a download

`SHA256SUMS.txt` lists the checksum of every file and is signed with the Lumino release key
(ed25519, `SHA256SUMS.txt.sig`, base64). Public key:

```
CK1TEM6TZg/WTFIoj/e46uM9J5TtSx7RFQ5P6fUXFGE=
```

The self-updater refuses any file that doesn't match a checksum signed with this key. The install
scripts refuse any file that doesn't match its checksum; `install.sh` also verifies this
signature when OpenSSL 3 is available (not with the LibreSSL of macOS), `install.ps1` doesn't. To check by
hand: `sha256sum -c SHA256SUMS.txt --ignore-missing`, then verify the signature with any ed25519
tool, e.g. in Python with `cryptography`:

```python
import base64
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
key = Ed25519PublicKey.from_public_bytes(base64.b64decode("CK1TEM6TZg/WTFIoj/e46uM9J5TtSx7RFQ5P6fUXFGE="))
key.verify(base64.b64decode(open("SHA256SUMS.txt.sig").read()), open("SHA256SUMS.txt", "rb").read())
print("signature ok")
```
