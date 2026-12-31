# Axis: User Interface

Load when the change renders UI: components, templates, views, styles, or user-facing strings and translation catalogues. Use with `review-angles.md`; XSS is in its Security section.

- Accessibility: labels and accessible names on controls, keyboard operation and focus order, focus moved and restored around dialogs, colour contrast, information not carried by colour alone.
- Internationalization: hard-coded user-facing strings, string concatenation instead of placeholders, pluralization, dates, numbers and currency formatted for the locale, right-to-left layout.
- States: loading, empty, error and partial-data states handled, not only the happy path; double submission prevented while a request is in flight.
- Requests in flight: a response that lands after the user changed something (an earlier save finishing after a newer edit, a slow read after a fast one) must not overwrite the newer state. A refresh or event that arrives while the view is busy is queued, not dropped. A failed read shows an error, not an empty list or a deleted item.
- Changed elsewhere: when the item being edited changes or is removed by someone else, the editor keeps the user's draft and offers a way on (reload, keep my draft, save it as new), not only a refreshed list. An outcome the server couldn't confirm is shown as unconfirmed, and the state is read again before the same action is offered.
- Linked options (Write requires Read): walk every single-step transition in both directions, not only the one the author handled, and check the invariant after each.
- A control that redraws must stay the same instance under the framework's identity rules (stable key, same element type, unchanged keyed parents), or have its focus, selection and scroll restored afterwards; an id alone proves nothing, so check it with the keyboard.
- Layout: responsive at the sizes the project supports; long text, large numbers and translated strings that are longer than English.
