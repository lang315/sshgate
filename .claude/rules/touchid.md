---
paths:
  - "app/touchid/**"
  - "app/view/touch.go"
  - "app/native/touchid/**"
  - "app/scripts/build-touchid.sh"
---

# Touch ID

- Touch ID (`touchid`, `view/touch.go`, spec `2026-10-12-touchid-unlock-design.md`; helper source `app/native/touchid/main.swift`): `touchid.Manager` runs `sshgate-touchid` (`available`, `enroll`, `unlock`; exit 2 cancelled, 3 key gone, 4 not usable; `key-create` and `key-sign` serve Keychain keys with no biometry, exit 3 only when the blob no longer loads (a failed signature is exit 1), 5 no Secure Enclave, and never call `available()`, which needs biometrics: the key is made with `kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly` and `[.privateKeyUsage]`, so it signs while the Mac is locked after the first unlock) and keeps `touchid.json`; the password goes helper → manager → the hub's `unlock` and never into a view. Settings' Unlock section (macOS only) turns it on with the master password typed again; Save applies Touch ID first, then the limit if it changed, and a Touch ID error leaves the limit unsaved. The unlock screen has an **Unlock with Touch ID** button and asks by itself once per locked episode (`model.AutoTouch`: at start with the window focused, or on the first focus while locked; never at the moment of locking). A typed unlock that succeeds, or a hub that stops, cancels a dialog still up. Tests use `touchid/testdata/fake-touchid.sh`; the real helper is a hand check.
