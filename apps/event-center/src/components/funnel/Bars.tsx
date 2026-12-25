import "./bars.css";

/**
 * Horizontal bars of one chart: every bar of every group is drawn on ONE axis (the biggest value of the chart).
 * The number stands as text above its bar, so nothing is read from the colour alone. A second series is told
 * apart by an outlined bar of the same hue, named in the legend. The widths are set through the CSSOM (React
 * `style`), which `style-src 'self'` allows.
 */
export interface Bar {
  readonly series: 0 | 1;
  /** Null when the number cannot be drawn on this axis: only the text is shown. */
  readonly value: number | null;
  readonly text: string;
}

export interface BarGroup {
  readonly id: string;
  readonly name: string;
  readonly bars: readonly Bar[];
}

export function Bars({ groups, legend, testId }: { groups: readonly BarGroup[]; legend?: readonly string[]; testId: string }) {
  const max = groups.reduce((m, g) => g.bars.reduce((n, b) => Math.max(n, b.value ?? 0), m), 0);
  return (
    <div className="bars" data-testid={testId}>
      {legend !== undefined && (
        <ul className="bars-legend">
          {legend.map((name, i) => (
            <li key={name}>
              <span className={`bars-swatch bars-series-${i}`} aria-hidden="true" />
              {name}
            </li>
          ))}
        </ul>
      )}
      <ul className="bars-groups">
        {groups.map((g) => (
          <li key={g.id} data-testid={`${testId}-row`}>
            <p className="bars-name">{g.name}</p>
            {g.bars.map((b) => (
              <div key={b.series} className="bars-item">
                <p className="bars-value">{b.text}</p>
                {b.value !== null && (
                  <div className="bars-track" aria-hidden="true">
                    {b.value > 0 && max > 0 && <div className={`bars-bar bars-series-${b.series}`} style={{ width: `${(b.value / max) * 100}%` }} />}
                  </div>
                )}
              </div>
            ))}
          </li>
        ))}
      </ul>
    </div>
  );
}
