"""Render every variant-*.html in this folder to A4 PDF (Chromium print) and a PNG preview.

Run from anywhere:  python docs/sales/pricing-teaser/render.py
Prints the page count and embedded fonts of each PDF, so a missing Cyrillic font or a second
page shows up at once.
"""
import pathlib

import pymupdf as fitz
from playwright.sync_api import sync_playwright

HERE = pathlib.Path(__file__).resolve().parent


def main() -> None:
    pages = sorted(HERE.glob("variant-*.html"))
    with sync_playwright() as p:
        browser = p.chromium.launch()
        page = browser.new_page()
        for html in pages:
            pdf = html.with_suffix(".pdf")
            page.goto(html.as_uri())
            page.wait_for_load_state("networkidle")
            page.evaluate("document.fonts.ready")
            overflow = page.evaluate(
                "(() => { const p = document.querySelector('.page');"
                " return p.scrollHeight - p.clientHeight; })()"
            )
            page.pdf(path=str(pdf), format="A4", print_background=True,
                     margin={"top": "0", "right": "0", "bottom": "0", "left": "0"})
            doc = fitz.open(pdf)
            fonts = sorted({f[3] for i in range(doc.page_count) for f in doc.get_page_fonts(i)})
            doc[0].get_pixmap(dpi=110).save(str(html.with_suffix(".png")))
            print(f"{pdf.name}: pages={doc.page_count} overflow_px={overflow} fonts={fonts}")
            doc.close()
        browser.close()


if __name__ == "__main__":
    main()
