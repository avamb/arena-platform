const DAY = 86_400_000;

export function countdownLabel(end: number, now: number, mode: 'start' | 'end' = 'end'): string {
  const remaining = end - now;
  if (remaining <= 0) return '';
  if (remaining > 7 * DAY) {
    const date = new Intl.DateTimeFormat('ru', { day: 'numeric', month: 'long' }).format(end);
    return mode === 'start' ? `Акция начнётся ${date}` : `Акция действует до ${date}`;
  }
  const seconds = Math.ceil(remaining / 1000);
  const days = Math.floor(seconds / 86_400);
  const clock = [Math.floor(seconds / 3600) % 24, Math.floor(seconds / 60) % 60, seconds % 60]
    .map((part) => String(part).padStart(2, '0')).join(':');
  const duration = `${days ? `${days} д ` : ''}${clock}`;
  return mode === 'start' ? `Акция начнётся через ${duration}` : `До конца акции: ${duration}`;
}
