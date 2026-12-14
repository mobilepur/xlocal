# Reference catalog fixture

`android` reuses the translations of `ios/Localizable.xcstrings` for identical
keys (`referenceCatalogs`). Expected for de: `business` is replaced with
"Unternehmen", `greeting`, `pageOfPages` and `days` are copied with Java
format arguments, `changed` is not copied because its English text differs.
fr gets nothing: `business` is not reviewed and `days` lacks Android's `many`.
