import { Fragment } from "react";
import { setRedactStyle } from "../../actions/settings";
import { REDACT_STYLE_GROUPS } from "../../domain/catalog";
import type { RedactStyle } from "../../domain/types";
import { Icon, List } from "../../ui";

/** Pick how redacted text looks. Each tile previews the pattern on a line of text. */
export function RedactStyleGallery({ value }: { value: RedactStyle }) {
  return (
    <List className="rgal">
      {REDACT_STYLE_GROUPS.map(([heading, styles]) => (
        <Fragment key={heading}>
          <div className="rg-h">{heading}</div>
          <div className="rgrid" role="radiogroup" aria-label={"涂抹样式 · " + heading}>
            {styles.map(([v, label]) => {
              const on = value === v;
              return (
                <button key={v} type="button" className="rtile" role="radio" aria-checked={on} onClick={() => setRedactStyle(v)}>
                  <span className="pp">
                    姓名：<span className="rsw" data-redact={v}></span>
                  </span>
                  <span className="lb">
                    {on && <Icon name="check" size={12} strokeWidth={2.6} />}
                    {label}
                  </span>
                </button>
              );
            })}
          </div>
        </Fragment>
      ))}
    </List>
  );
}
