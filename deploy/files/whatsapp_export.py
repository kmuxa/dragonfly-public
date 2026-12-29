"""Turn a WhatsApp "Export chat" zip into a page you can read in a browser.

WhatsApp writes one .txt with a line per message, plus the attached media when
you export "with media". Its date and time format follow the phone's locale,
so the dates are shown as written rather than parsed into one format.

    convert(zip_path, out_dir, chat_name) -> {"messages": n, "media": n}

writes out_dir/index.html, out_dir/chat.txt and out_dir/media/*. Only the
Python standard library is used.
"""

import hashlib
import html
import os
import re
import shutil
import zipfile

# Android: "29/12/2026, 10:15 - Ama: hi" or "12/29/26, 10:15 AM - Ama: hi".
# iPhone:  "[29/12/2026, 10:15:01] Ama: hi". Some locales use . or - in dates.
_ANDROID = re.compile(
    r"^\u200e?(\d{1,4}[./-]\d{1,2}[./-]\d{1,4}),?\s+"
    r"(\d{1,2}[:.]\d{2}(?:[:.]\d{2})?(?:\s?[\u202f ]?[APap]\.?\s?[Mm]\.?)?)\s+-\s+(.*)$"
)
_IOS = re.compile(
    r"^\u200e?\[(\d{1,4}[./-]\d{1,2}[./-]\d{1,4}),?\s+"
    r"(\d{1,2}[:.]\d{2}(?:[:.]\d{2})?(?:\s?[\u202f ]?[APap]\.?\s?[Mm]\.?)?)\]\s+(.*)$"
)
# "IMG-20261229-WA0001.jpg (file attached)" or "<attached: 00000012-PHOTO-2026-12-29.jpg>"
_ATTACHED = [
    re.compile(r"^\u200e?(.+?\.[A-Za-z0-9]{1,5})\s+\(file attached\)\s*(.*)$", re.S),
    re.compile(r"^\u200e?<attached:\s*(.+?)>\s*(.*)$", re.S),
]
_URL = re.compile(r"https?://[^\s<>\"']+")

IMAGE = {".jpg", ".jpeg", ".png", ".gif", ".webp", ".heic"}
VIDEO = {".mp4", ".mov", ".3gp", ".webm", ".mkv"}
AUDIO = {".opus", ".ogg", ".mp3", ".m4a", ".aac", ".amr", ".wav"}

CHAT_NAME = re.compile(r"^WhatsApp Chat(?: with | - )(.+?)(?: \(\d+\))?\.(?:zip|txt)$", re.I)


def chat_name_from(filename):
    """The chat's name from an export's file name, or None if it isn't one."""
    m = CHAT_NAME.match(os.path.basename(filename))
    return m.group(1).strip() if m else None


def parse(text):
    """Messages as dicts: date, time, sender ('' for system lines), text."""
    messages = []
    for line in text.splitlines():
        m = _ANDROID.match(line) or _IOS.match(line)
        if not m:
            if messages:  # a message that runs over several lines
                messages[-1]["text"] += "\n" + line
            continue
        date, time, rest = m.groups()
        sender, body = "", rest
        if ": " in rest:
            head, tail = rest.split(": ", 1)
            # A system line ("Ama added Kofi") has no ": "; names stay short.
            if len(head) <= 60:
                sender, body = head.strip("\u200e "), tail
        messages.append({"date": date, "time": time.replace("\u202f", " "), "sender": sender, "text": body})
    return messages


def attachment(text, available):
    """(file name, caption) when the message is an attached file we have."""
    for pattern in _ATTACHED:
        m = pattern.match(text.strip())
        if m:
            name = m.group(1).strip()
            if name in available:
                return name, m.group(2).strip()
    stripped = text.strip().strip("\u200e")
    if stripped in available:
        return stripped, ""
    return None, text


def _linkify(text):
    out, last = [], 0
    for m in _URL.finditer(text):
        out.append(html.escape(text[last:m.start()]))
        url = m.group(0)
        out.append(f'<a href="{html.escape(url)}" rel="noreferrer" target="_blank">{html.escape(url)}</a>')
        last = m.end()
    out.append(html.escape(text[last:]))
    return "".join(out).replace("\n", "<br>")


def _color(sender):
    hue = int(hashlib.sha1(sender.encode()).hexdigest()[:4], 16) % 360
    return f"hsl({hue} 55% 42%)"


def _media_html(name):
    src = "media/" + html.escape(name, quote=True)
    ext = os.path.splitext(name)[1].lower()
    if ext in IMAGE:
        return f'<a href="{src}" target="_blank"><img src="{src}" alt="" loading="lazy"></a>'
    if ext in VIDEO:
        return f'<video src="{src}" controls preload="metadata"></video>'
    if ext in AUDIO:
        return f'<audio src="{src}" controls preload="none"></audio>'
    return f'<a class="file" href="{src}" target="_blank">📎 {html.escape(name)}</a>'


PAGE = """<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{title}</title>
<style>
:root {{ color-scheme: light dark; --bg: #efeae2; --bubble: #fff; --text: #111b21; --muted: #667781; }}
@media (prefers-color-scheme: dark) {{ :root {{ --bg: #0b141a; --bubble: #202c33; --text: #e9edef; --muted: #8696a0; }} }}
body {{ margin: 0; background: var(--bg); color: var(--text); font: 15px/1.4 system-ui, sans-serif; }}
header {{ position: sticky; top: 0; padding: 12px 16px; background: #075e54; color: #fff; }}
header h1 {{ margin: 0; font-size: 18px; }} header p {{ margin: 2px 0 0; font-size: 12px; opacity: .8; }}
main {{ max-width: 860px; margin: 0 auto; padding: 12px; }}
.day {{ text-align: center; margin: 14px 0 6px; }}
.day span {{ background: var(--bubble); color: var(--muted); padding: 3px 10px; border-radius: 8px; font-size: 12px; }}
.msg {{ background: var(--bubble); border-radius: 8px; padding: 6px 9px; margin: 4px 0; max-width: 85%; width: fit-content; box-shadow: 0 1px .5px #0002; }}
.who {{ font-size: 13px; font-weight: 600; }} .when {{ color: var(--muted); font-size: 11px; text-align: right; }}
.sys {{ text-align: center; color: var(--muted); font-size: 12px; margin: 6px auto; }}
img, video {{ display: block; max-width: 100%; max-height: 420px; border-radius: 6px; margin: 4px 0; }}
audio {{ max-width: 100%; }} a {{ color: #027eb5; word-break: break-word; }}
</style></head>
<body><header><h1>{title}</h1><p>{count} messages · exported from WhatsApp · saved by Dragonfly</p></header>
<main>
{body}
</main></body></html>
"""


def render(chat_name, messages, available):
    parts, day = [], None
    for msg in messages:
        if msg["date"] != day:
            day = msg["date"]
            parts.append(f'<div class="day"><span>{html.escape(day)}</span></div>')
        if not msg["sender"]:
            parts.append(f'<p class="sys">{_linkify(msg["text"])}</p>')
            continue
        name, caption = attachment(msg["text"], available)
        content = _media_html(name) + (f"<div>{_linkify(caption)}</div>" if caption else "") if name else _linkify(msg["text"])
        parts.append(
            f'<div class="msg"><div class="who" style="color:{_color(msg["sender"])}">{html.escape(msg["sender"])}</div>'
            f'<div>{content}</div><div class="when">{html.escape(msg["time"])}</div></div>'
        )
    return PAGE.format(title=html.escape(chat_name), count=len(messages), body="\n".join(parts))


def convert(zip_path, out_dir, chat_name):
    """Unpack the export into out_dir and write index.html next to it."""
    media_dir = os.path.join(out_dir, "media")
    os.makedirs(media_dir, exist_ok=True)
    text, available = "", set()
    with zipfile.ZipFile(zip_path) as zf:
        for info in zf.infolist():
            if info.is_dir():
                continue
            name = os.path.basename(info.filename)
            if not name or name.startswith("."):
                continue
            if name.lower().endswith(".txt") and not text and (name.lower().startswith("whatsapp chat") or name == "_chat.txt"):
                text = zf.read(info).decode("utf-8", errors="replace")
                continue
            # basename() above keeps every file inside media/, whatever the zip says.
            with zf.open(info) as src, open(os.path.join(media_dir, name), "wb") as dst:
                shutil.copyfileobj(src, dst)
            available.add(name)
    if not text:
        raise ValueError("no chat text (.txt) in the export")
    with open(os.path.join(out_dir, "chat.txt"), "w", encoding="utf-8") as f:
        f.write(text)
    messages = parse(text)
    with open(os.path.join(out_dir, "index.html"), "w", encoding="utf-8") as f:
        f.write(render(chat_name, messages, available))
    if not available:
        os.rmdir(media_dir)
    return {"messages": len(messages), "media": len(available)}
