# Telegram Bot API Rich Messages — Official Feature Inventory

This inventory is based only on Telegram's official Bot API documentation.

## 1. What Rich Messages are

Telegram Rich Messages are structured messages for reports, AI-generated answers, documentation, technical papers, checklists, comparisons, and interactive flows. A bot can describe them with Rich Markdown, Rich HTML, or explicit input blocks.

`InputRichMessage` accepts exactly one of `html`, `markdown`, or `blocks`. It also supports optional `media`, `is_rtl`, and `skip_entity_detection` fields.

## 2. Limits

- 32,768 UTF-8 characters, including custom emoji alternative text and formula source.
- 500 blocks total, including nested blocks, list items, ordered-list items, table rows, quotation blocks, and details blocks.
- 16 levels of nested formatting and blocks.
- 50 media attachments in total.
- 20 table columns.

## 3. Rich text entities

`RichText` may be plain text, an array of RichText values, or one of these entities:

- Bold
- Italic
- Underline
- Strikethrough
- Spoiler
- Date/time
- Text mention
- Subscript
- Superscript
- Marked/highlighted text
- Inline code
- Custom emoji
- Mathematical expression
- URL
- Email address
- Phone number
- Bank card number
- TON address
- Username mention
- Hashtag
- Cashtag
- Bot command
- Anchor
- Anchor link
- Reference
- Reference link
- Rich message button

## 4. Rich block types

Explicit block mode currently supports:

- Paragraph
- Section heading
- Preformatted/code block
- Footer
- Divider
- Mathematical expression
- Anchor
- List
- Block quotation
- Expandable block quotation
- Pull quotation
- Collage
- Slideshow
- Table
- Details/collapsible details
- Map
- Buttons/button rows
- Animation
- Audio
- Document
- Photo
- Video
- Voice note
- Thinking block, intended for rich-message drafts/streaming

## 5. Rich Markdown

Supported content includes:

- Headings level 1–6
- Paragraphs
- Horizontal dividers
- Unordered lists
- Ordered lists
- Task lists with checked and unchecked items
- Nested formatting
- Bold, italic, strikethrough, inline code, marked text, spoiler, subscript, and superscript
- Block quotations
- Inline and block LaTeX/math
- Footnotes and referenced text
- Tables with alignment
- Media blocks for photo, video, audio, voice note, animation, and document
- Media captions
- Collages and slideshows
- Details blocks using `<details>` and `<summary>`
- HTML tags embedded where supported
- Automatic detection of URLs, email addresses, usernames, hashtags, cashtags, bot commands, phone numbers, and bank-card numbers

Inline URL forms include HTTP links, `mailto:`, `tel:`, `tg://user?id=...`, in-document anchors, custom emoji links, and date/time links.

Rich Markdown can use `tg://photo?id=...`, `tg://video?id=...`, `tg://document?id=...`, and `tg://audio?id=...` to reference media. The `media` field supplies the corresponding uploaded or reusable media.

## 6. Rich HTML

Supported inline tags include:

- `<b>`, `<strong>`
- `<i>`, `<em>`
- `<u>`, `<ins>`
- `<s>`, `<strike>`, `<del>`
- `<code>`
- `<mark>`
- `<sub>`, `<sup>`
- `<tg-spoiler>`
- `<a>` for URLs, mentions, anchors, and references
- `<tg-reference>`
- `<tg-emoji>` and emoji image form
- `<tg-time>`
- `<tg-math>`

Supported block HTML includes:

- `<h1>` through `<h6>`
- `<p>`
- `<pre>` and `<pre><code class="language-...">`
- `<footer>`
- `<hr>`
- `<ul>`, `<ol>`, `<li>`
- Checkbox inputs for task lists
- `<blockquote>` and expandable blockquotes
- `<aside>` pull quotes
- `<img>`, `<video>`, `<audio>`, `<tg-document>`
- `<figure>`, `<figcaption>`, `<cite>`
- `<tg-map>`
- `<tg-collage>`
- `<tg-slideshow>`
- `<table>`, `<caption>`, `<tr>`, `<th>`, `<td>`
- `<details>`, `<summary>`
- `<tg-math-block>`
- `<tg-button>` and `<tg-button-row>`

Table HTML supports bordered, striped, and compact styling; captions; cell alignment; vertical alignment; `colspan`; `rowspan`; and ordered-list options such as `start`, `type`, `reversed`, and explicit `value`.

## 7. Media

Rich messages support photo, video, audio, voice note, animation, and document media. Media can have captions and credits. Media blocks use HTTP/HTTPS URLs in explicit block mode. Rich Markdown/HTML can reference media using Telegram `tg://` media links and the `media` field.

## 8. Maps, collages, and slideshows

- Maps support latitude, longitude, and zoom.
- Collages combine media items in one visual group and can have captions.
- Slideshows combine media items in a slideshow and can have captions.

## 9. Buttons and interaction

A Rich Message button can have exactly one action type in addition to its text and optional style:

- URL button
- Callback-data button, with 1–64 bytes of callback data
- Web App button
- Login URL button
- Switch inline query button
- Switch inline query in current chat button
- Switch inline query in chosen chat button, with user/bot/group/channel chat filters
- Copy-text button
- Disabled button

Button styles are `danger`, `success`, `primary`, and `link`. The `link` style is only allowed for callback buttons. Button text may contain plain text, custom emoji, and date/time entities.

Rich HTML supports inline buttons and button rows. Button rows can be aligned left, center, or right.

## 10. Sending, editing, and streaming

The official API provides:

- `sendRichMessage` to send a Rich Message.
- `sendRichMessageDraft` to stream a partial Rich Message while it is being generated.
- `editMessageText` with a `rich_message` parameter to edit a rich message.
- `editEphemeralMessageText` with a `rich_message` parameter for ephemeral rich messages.
- `InputRichMessageContent` for rich message content in inline, guest, and Web App query results.

Rich-message drafts support the `Thinking` block. The newer draft controls include `can_stop` and `keep_on_stop`, and Telegram sends a `stopped_message_generation` update when a user stops generation.

Rich Messages can also be used with ephemeral-message parameters, allowing structured content to be visible only to a specific user in a group.

## Official sources

- [Telegram Bot Features — Rich Messages](https://core.telegram.org/bots/features#rich-messages)
- [Telegram Bot API — Rich messages](https://core.telegram.org/bots/api/rich-messages)
- [InputRichMessage](https://core.telegram.org/bots/api/types/inputrichmessage)
- [InputRichBlock](https://core.telegram.org/bots/api/types/inputrichblock)
- [RichBlock](https://core.telegram.org/bots/api/types/richblock)
- [RichText](https://core.telegram.org/bots/api/types/richtext)
- [RichMessage](https://core.telegram.org/bots/api/types/richmessage)
- [RichMessageButton](https://core.telegram.org/bots/api/types/richmessagebutton)
- [Bot API changelog — Rich Messages](https://core.telegram.org/bots/api-changelog)
