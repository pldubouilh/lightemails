# htmltext

Turns an HTML email into the plain text a person reading it would see.

```go
text := htmltext.Text(htmlBody)
```

- The HTML is parsed with [golang.org/x/net/html](https://pkg.go.dev/golang.org/x/net/html), the way a browser does, so broken or unclosed markup is handled like a browser would.
- Blocks, line breaks, list items and table rows are laid out roughly as they would be on screen. Links become `text <url>`.
- `<head>`, `<script>`, `<style>`, `<noscript>`, `<template>`, `<iframe>` and `<object>` are dropped.
- Hidden elements are dropped too, so that an email cannot slip instructions to an AI agent past its reader: the `hidden` attribute, `display:none`, `visibility:hidden`, text too small or too transparent to see, zero-size boxes with hidden overflow, text pushed off screen, and text the colour of its background.

Limits: only inline `style` attributes are read. Rules from `<style>` blocks (e.g. a class set to `display:none`) and colours inherited from parent elements are not taken into account.
