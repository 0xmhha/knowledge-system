'use client';

interface Props {
  onSearch: () => void;
  onFilters: () => void;
}

// SideNav is the narrow navigation strip on the left edge. The buttons show
// only an icon; the label appears beside the strip on hover.
export default function SideNav({ onSearch, onFilters }: Props) {
  const items = [
    { icon: '🔍', label: 'Search', onClick: onSearch },
    { icon: '⚙', label: 'Filters', onClick: onFilters },
  ];
  return (
    <nav className="side-nav" aria-label="Main navigation">
      <ul className="side-nav-items">
        {items.map(item => (
          <li key={item.label} className="side-nav-item">
            <button
              type="button"
              className="side-nav-btn"
              onClick={item.onClick}
              aria-label={item.label}>
              <span className="side-nav-icon" aria-hidden="true">{item.icon}</span>
            </button>
            {/* Tooltip rendered as a sibling of the button so absolute
                positioning can float it outside the column. */}
            <span className="side-nav-tooltip" role="tooltip">{item.label}</span>
          </li>
        ))}
      </ul>
    </nav>
  );
}
