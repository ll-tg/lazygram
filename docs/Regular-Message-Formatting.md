# Regular Message Formatting

The channel post bot uses the shortest-syntax `/post` route. It sends to the channel verified by `/set`; the incoming administrator chat is not used as the post destination. Put the post text first and append `HTML`, `MARKDOWN`, or `MARKDOWNV2` to select Telegram's `parse_mode`.

```lz
/post "<b>Bold</b> and <i>italic</i>" HTML
/post "*bold* and _italic_" MARKDOWNV2
```

For the channel bot's `/post` route, the requested Markdown-like syntax is converted to Telegram HTML before `sendMessage`. Existing Telegram HTML tags are also accepted and preserved. This keeps the `.lz` bot source readable while using Telegram's native HTML entities on the wire.

## HTML syntax

HTML is the recommended spelling when a post contains several formatting entities because the tags are explicit and readable:

```lz
/post "<b>Bold</b>\n<i>Italic</i>\n<u>Underline</u>\n<s>Strikethrough</s>\n<tg-spoiler>Spoiler</tg-spoiler>\n<code>inline code</code>" HTML
```

The supported equivalents are:

| Feature | Telegram HTML |
| --- | --- |
| Bold | `<b>bold</b>` or `<strong>bold</strong>` |
| Italic | `<i>italic</i>` or `<em>italic</em>` |
| Underline | `<u>underline</u>` or `<ins>underline</ins>` |
| Strikethrough | `<s>strike</s>`, `<strike>strike</strike>`, or `<del>strike</del>` |
| Spoiler | `<tg-spoiler>hidden</tg-spoiler>` or `<span class="tg-spoiler">hidden</span>` |
| Inline code | `<code>code</code>` |
| Code block | `<pre>code</pre>` or `<pre><code class="language-python">...</code></pre>` |
| Hyperlink | `<a href="https://example.com">link</a>` |
| User mention | `<a href="tg://user?id=123456789">User</a>` |
| Date/time | `<tg-time unix="1647531900" format="wDT">date</tg-time>` |
| Quote | `<blockquote>quoted text</blockquote>` |
| Expandable quote | `<blockquote expandable>hidden quoted text</blockquote>` |

A multiline HTML example:

```lz
/post "<b>Movie Title</b>\n<blockquote>1st Line\n2nd Line\n3rd Line</blockquote>\n<blockquote expandable>1st Line\n2nd Line\n3rd Line\n4th Line\n5th Line</blockquote>\n<a href=\"https://example.com\">Trailer</a>" HTML
```

For an expandable quote, the bot specification requires at least five lines of hidden content. Telegram accepts the `expandable` attribute; a bot can enforce the five-line policy before sending if that policy is needed by the application.

## Channel post shorthand

The channel bot accepts these post spellings and converts them to HTML:

````text
**bold**
__italic__
~~strikethrough~~
||spoiler||
_underline_
`inline code`
```python
print("Hello World")
```
[Hyperlink](https://example.com)
[User](tg://user?id=123456789)
<<Single line quote>>
<<
1st Line
2nd Line
3rd Line
>>
<<
1st Line
2nd Line
3rd Line
4th Line
5th Line
/>>
````

`/>>` becomes an expandable quote only when it contains five or more lines. With fewer lines it becomes an ordinary quote.

The following are Telegram **MarkdownV2** spellings:

````text
*bold*
_italic_
__underline__
~strikethrough~
||spoiler||
`inline code`
```python
print("Hello World")
```
[Hyperlink](https://example.com)
[User](tg://user?id=123456789)
![22:45](tg://time?unix=1647531900&format=t)
````

The `**bold**`, `~~strikethrough~~`, and reversed underline/italic spellings commonly seen in Rich Markdown or GitHub Markdown are not the same as Telegram's regular `MarkdownV2` grammar. Use `HTML` with HTML tags, or use the exact MarkdownV2 grammar above.

Official references:

- [Telegram Bot API: Formatting options](https://core.telegram.org/bots/api/formatting)
- [Telegram Bot API: Rich messages](https://core.telegram.org/bots/api/rich-messages)
