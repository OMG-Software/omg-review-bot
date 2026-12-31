# Axis: Untrusted Parsing

Load when the change parses, decodes or deserializes data from outside the trust boundary, or writes a parser, lexer, decoder or regular expression for such data. That includes request bodies, uploaded files, messages from other systems, user-supplied configuration, XML, YAML, JSON, CSV, images, protocol buffers and custom binary formats. Use with `review-angles.md`, whose Security section names deserialization, XXE and ReDoS. `axes/files-and-processes.md` covers archives.

- **Unsafe deserialization.** Never deserialize untrusted data with a format that can build arbitrary objects:
  - Python `pickle`, `marshal` and `shelve`;
  - `yaml.load` without a safe loader;
  - Java `ObjectInputStream`;
  - .NET `BinaryFormatter`;
  - PHP `unserialize`;
  - Ruby `Marshal.load`;
  - JSON libraries with polymorphic typing turned on (Jackson default typing, Json.NET `TypeNameHandling`).
- **XML.** Turn off DTDs, external entities and XInclude, so neither XXE nor entity expansion (the billion laughs) can run. Use the hardened parser or the settings the language's security guidance gives.
- **Limits before allocation.** Cap the input size, nesting depth, element count and string length before the parser builds the whole structure. Deep nesting overflows recursive parsers. Cap decompressed size and ratio too.
- **Regular expressions.** A pattern with nested or overlapping quantifiers (`(a+)+`, `(a|aa)*`) can take exponential time on crafted input. Use a linear-time engine (RE2, Rust `regex`, Go `regexp`), rewrite the pattern, or bound the input length and set a timeout.
- **Numbers.** Watch for overflow, and for `NaN` and `Infinity` accepted where they make no sense. Large JSON integers lose precision in some languages. Look for negative values where only positive ones make sense, and decimal separators that change with locale.
- **Text.** Reject invalid UTF-8 or handle it on purpose. Normalise Unicode before comparing or checking uniqueness, and watch for look-alike characters in identifiers. Stop NUL bytes before C APIs and file paths, and CR or LF before headers and log lines.
- **Strictness and parser differentials.**
  - Decide how to handle duplicate keys, unknown fields and trailing data, and reject what you can't handle.
  - Two components that parse the same bytes differently can be played against each other. This happens when a proxy checks one reading and the application uses another, or a signature is checked over one parse while the data comes from a second.
  - Parse once, and use that one result everywhere.
- **Validation into types.** Validate at the boundary into typed values (a schema, constructors that refuse bad input), and reject rather than coerce. Code after the boundary should not see raw parsed maps.
- **Hand-written parsers and decoders.**
  - Check every read against the bytes remaining, and every length field against the input left.
  - Check offset arithmetic for overflow.
  - Bound loops by the input, not by a count the input supplies.
  - Add a fuzz target where the project has fuzzing, and a test for each malformed case the parser rejects.
- **Errors.** A parse error must not expose internals, or leave state half applied from a partial parse.
- **Output others parse.** Text the change writes into a format that someone else parses needs escaping for that format. Examples are CSV cells starting with `=`, `+`, `-` or `@` (spreadsheet formulas), and values in headers, log lines or generated config.
