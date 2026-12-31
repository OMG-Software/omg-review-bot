# Axis: Cryptography

Load when the change encrypts, decrypts, signs, verifies, hashes for integrity or identity, derives or stores keys, generates secrets or nonces, configures TLS, SSH or certificates, chooses a cryptographic library or algorithm, or changes a format that carries keys, ciphertexts or signatures. Use with `review-angles.md`. `axes/access.md` covers what tokens and sessions grant, and this axis covers how they are protected.

## Policy: the strongest post-quantum cryptography

This is the reviewer's own standard, and it applies even where the project's docs allow less. Where the project's own policy (an ADR, a crypto inventory or CBOM) is stricter, follow that. Where it is weaker, cite both in the finding.

Classical public-key cryptography alone is not accepted: RSA, finite-field or elliptic-curve Diffie-Hellman (including X25519 and X448), ECIES, ECDSA, EdDSA (Ed25519, Ed448) and DSA. A hybrid that pairs a classical algorithm with the expected post-quantum one is accepted, because the post-quantum half carries the security.

| Use | Expected | Weaker, so it needs a justification |
|---|---|---|
| Key establishment, public-key encryption, key wrapping to a public key | ML-KEM-1024 (FIPS 203), alone or in a hybrid. In TLS 1.3, the `SecP384r1MLKEM1024` group, or pure ML-KEM-1024 where both ends support it | ML-KEM-768 or ML-KEM-512, or hybrids built on them (`X25519MLKEM768`, `SecP256r1MLKEM768`) |
| Signatures | ML-DSA-87 (FIPS 204), alone or in a composite. SLH-DSA (FIPS 205) at the 256-bit category (`-256s`, `-256f`) where only hash-based assumptions will do, such as root and long-lived keys. LMS or XMSS (SP 800-208) at 256 bits for firmware and software signing, only with state handling that can never reuse a one-time key | ML-DSA-65 or ML-DSA-44, or SLH-DSA below the 256-bit category |
| Symmetric encryption | AES-256 (GCM or GCM-SIV), ChaCha20-Poly1305, or XChaCha20-Poly1305 | AES-128 or AES-192 |
| Hashing, MACs, key derivation | SHA-384, SHA-512, SHA3-384, SHA3-512 or SHAKE256; HMAC with SHA-384 or SHA-512; HKDF with SHA-384 or SHA-512; KMAC256 | SHA-256, SHA3-256, HMAC-SHA-256, HKDF-SHA-256, KMAC128 |
| Passwords | Argon2id with parameters at or above current guidance (OWASP or RFC 9106) | scrypt, bcrypt, or PBKDF2-HMAC-SHA-512 where FIPS requires it, with a high iteration count |
| Randomness | The operating system's CSPRNG, through the language's crypto API | Nothing weaker is accepted |

Never accepted, for any security purpose:
- MD5, SHA-1, DES, 3DES, RC4 and Blowfish;
- ECB mode, and unauthenticated CBC or CTR;
- RSA with PKCS#1 v1.5 encryption;
- a non-cryptographic random generator (`Math.random`, `rand()`, `random.random`) for keys, nonces, tokens or salts;
- any primitive or protocol the project designed itself.

Algorithms that are still drafts are not accepted without a justification, because their parameters and encodings can still change: FN-DSA (Falcon, draft FIPS 206) and HQC (draft FIPS 207) at the time of writing. Check NIST's current status before relying on this line.

### When weaker is acceptable

Only two reasons justify less than the expected choice:

1. **The spec or the counterpart doesn't allow it.** The protocol, standard, external party or hardware the code must work with defines or supports nothing stronger. Examples:
   - the TLS groups that browsers actually offer;
   - WebAuthn authenticators that sign only with ES256 or EdDSA;
   - certificates from a public CA;
   - an HSM, TPM or secure element with no post-quantum support;
   - a format that fixes its hash;
   - a regulator that mandates an algorithm.
2. **Performance would be a real problem.** It has to be measured, on a real path, against a stated budget. Post-quantum keys and signatures are large: ML-DSA-87 signatures are about 4.6 KB, ML-KEM-1024 ciphertexts about 1.5 KB, and SLH-DSA-256 signatures about 30–50 KB. They may not fit:
   - a 4 KB cookie;
   - an HTTP header limit;
   - a UDP datagram or MTU;
   - a database column;
   - a constrained device's memory or energy;
   - a hot path's latency budget.

A justification counts only when all of these hold:
- It is written where the next reader will find it: a comment at the choice, an ADR, or the project's crypto inventory.
- It names the spec clause, the counterpart, or the measurement and the budget it breaks.
- It uses the strongest option that does fit. A post-quantum hybrid at a lower level is acceptable where the top level can't be used; classical-only is not.
- Where the constraint is temporary, it links an issue to move up when the constraint lifts.

"Performance" with no measurement, or "interoperability" with no named counterpart, is not a justification.

### Severity

- `[P2] MAJOR`: the change adds or extends classical-only public-key cryptography without a valid justification. This covers a new call site, key, configuration, protocol option or dependency default. It blocks the merge under this policy. Say in the body when the data sealed today must stay secret for years (backups, archives, stored personal data, long-lived tunnels), because it can be recorded now and decrypted later. Say so too when a signature must stay trustworthy for years (firmware, root and release keys). Those are the ones to fix first.
- `[P2] MAJOR`: a primitive from the never-accepted list used for a security purpose, or a misuse below that breaks confidentiality, integrity or authentication. Rank by impact, up to `[P1]`.
- `[P3] MINOR (Defect)`: a weaker post-quantum level or a weaker symmetric choice from the table without a justification, or with one that fails the tests above.
- Attribution (`reporting.md`, "Classifying a finding"):
  - a new call site, key, configuration or default that uses classical-only cryptography is `introduced`;
  - widening an existing classical scheme to new data or new parties is `worsened`;
  - newly relying on an existing classical channel for something it never protected is `exposed`;
  - classical cryptography on a path the change only passes through is `pre-existing`. Report it in its own section, and it doesn't block the merge.

## Checks

- **Library.** Use a vetted, maintained implementation, constant-time for secret data, from a FIPS-validated module or a well-audited library. A post-quantum implementation its maintainers describe as research or prototyping code is not for production. Check the version the lockfile pins, and the project's own rules on crypto dependencies.
- **KEM use.**
  - Derive keys from a KEM's shared secret through a KDF bound to the context: protocol label, both parties, the transcript or the ciphertext. Never use the shared secret directly as a long-lived key.
  - A hybrid must combine both shared secrets with a standard combiner that also binds the ciphertexts and public keys. Concatenating or XOR-ing them alone is not enough.
  - Decapsulation failure is implicit in ML-KEM: don't add a check that turns it into an error an attacker can observe.
- **Signatures.**
  - Verify before using anything the signature covers, over the exact bytes that were signed.
  - Verify with the expected key: pinned, or found by an identifier from a trusted source, never a key the message itself supplies.
  - Use ML-DSA's context string or another domain separator, so a signature for one purpose can't be replayed for another.
  - Keep hedged (randomized) signing unless a spec requires deterministic signing.
- **AEAD and nonces.**
  - A nonce is never reused under one key. Random 96-bit nonces with AES-GCM are safe only up to about 2^32 messages per key, so use a counter, XChaCha20-Poly1305 or AES-GCM-SIV, or rotate the key.
  - Put the context (record ID, purpose, version) in the associated data, so a ciphertext can't be moved to another record.
  - Decryption failure must give one error that reveals nothing about which check failed.
- **Keys.**
  - Generate them with the CSPRNG at the algorithm's size.
  - Give each key one purpose, and derive subkeys with distinct labels.
  - Store them encrypted, or in an HSM or KMS. Never log them, put them in errors, or keep them in source.
  - Zeroize them after use where the language allows (`zeroize` in Rust, `memset_s` or `explicit_bzero` in C).
  - Have a rotation and revocation path, with key IDs stored next to what each key protects.
- **Comparisons.** Compare MACs, tokens, password hashes and other secrets in constant time.
- **Agility and downgrade.**
  - Stored and wire formats carry an algorithm identifier or version, so data can be moved to a stronger algorithm.
  - Negotiation prefers the strongest option and can't be pushed down to a classical-only or weaker one by an attacker in the middle.
  - Reject unknown algorithms and `none`, and take the algorithm from the key's configuration, not from the message (JWT `alg` confusion).
  - Data already sealed with an old algorithm needs a plan to re-seal or retire it.
- **TLS and certificates.**
  - TLS 1.3, with 1.2 only under a justification.
  - Certificate and hostname verification on: no `InsecureSkipVerify`, `verify=False` or trust-all managers.
  - Post-quantum hybrid groups first in the preference order.
  - Pinning, if used, has a rotation story.
- **Sizes and formats.** Post-quantum keys, ciphertexts and signatures are larger. Check that every place they go has room, at the largest parameter set the code can use: columns, headers, cookies, length prefixes, buffers, QR codes, URLs and message limits.
- **Inventory.** If the project keeps a crypto inventory (CBOM, a crypto policy doc), a new algorithm, key or use belongs in it in the same change.
- **Tests.**
  - Known-answer tests (NIST ACVP or the library's vectors) for any wrapper that encodes or decodes.
  - Negative tests: a tampered ciphertext, a wrong key, a wrong context or associated data, a truncated signature and an unknown algorithm are each rejected, and the test asserts the exact error.
