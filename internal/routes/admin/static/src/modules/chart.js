// Chart.js module for time-series visualization
import {
  Chart,
  Filler,
  LineController,
  LineElement,
  LinearScale,
  PointElement,
  Tooltip,
} from 'chart.js';

Chart.register(
  Filler,
  LineController,
  LineElement,
  LinearScale,
  PointElement,
  Tooltip,
);


// Color scheme matching the design system
const COLORS = {
  cyan: '#00d9b1',
  cyanLight: 'rgba(0, 217, 177, 0.1)',
  purple: '#8b5cf6',
  purpleLight: 'rgba(139, 92, 246, 0.1)',
  green: '#22c55e',
  greenLight: 'rgba(34, 197, 94, 0.15)',
  red: '#ef4444',
  redLight: 'rgba(239, 68, 68, 0.15)',
  gridColor: '#2d333b',
  textColor: '#8b939f',
  textPrimary: '#ffffff'
};

const hourFormat = { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' };
const dayFormat = { month: 'short', day: 'numeric' };
const yearFormat = { year: 'numeric', month: 'short', day: 'numeric' };
const tooltipFormat = { dateStyle: 'medium', timeStyle: 'medium' };

function formatTimestamp(ms, options) {
  if (globalThis.Temporal?.Instant) {
    return Temporal.Instant.fromEpochMilliseconds(Math.round(ms)).toLocaleString(undefined, options);
  }
  return new Date(ms).toLocaleString(undefined, options);
}

function timeAxis(points) {
  const first = points[0]?.x;
  const last = points.at(-1)?.x;
  const span = last - first;
  const day = 86400000;
  const format = span < 7 * day ? hourFormat : span < 90 * day ? dayFormat : yearFormat;
  return {
    type: 'linear',
    bounds: 'data',
    // Avoid a percentage-based range around an epoch timestamp for a single bucket.
    ...(span === 0 && { min: first - 3600000, max: first + 3600000 }),
    title: { display: true, text: 'Time', color: COLORS.textColor,
      font: { family: "'Inter', sans-serif", size: 12, weight: '500' } },
    grid: { color: COLORS.gridColor, drawBorder: false },
    ticks: {
      display: points.length > 0,
      color: COLORS.textColor,
      font: { family: "'Inter', sans-serif", size: 11 },
      maxRotation: 0,
      maxTicksLimit: 8,
      callback: value => formatTimestamp(value, format)
    }
  };
}

const chartConfigs = {
  proofsChart: data => createChartConfig(data, 'Proof Count'),
  blindSigsChart: data => createChartConfig(data, 'Signature Count'),
  lnChart: createLnChartConfig,
};
const chartSelector = Object.keys(chartConfigs).map(id => 'canvas#' + id).join(', ');
const chartInstances = new WeakMap();

function getChartData(canvas) {
  const canvasId = canvas.id;
  let data = null;

  const attrData = canvas.getAttribute('data-chart');
  if (attrData) {
    try {
      data = JSON.parse(attrData);
    } catch (error) {
      console.error(`Failed to parse data-chart for ${canvasId}:`, error);
    }
  }

  if (!data) {
    const dataElement = document.getElementById(canvasId + 'Data');
    if (dataElement) {
      try {
        data = JSON.parse(dataElement.textContent);
      } catch (error) {
        console.error(`Failed to parse legacy data element for ${canvasId}:`, error);
      }
    }
  }

  return data;
}

/**
 * Create chart configuration
 * @param {Array} data - Array of {timestamp, totalAmount, count} objects
 * @param {string} countLabel - Label for the count axis (e.g., 'Proof Count' or 'Signature Count')
 */
 function createChartConfig(data, countLabel) {
  // Transform data for Chart.js
  const chartData = data.map(point => ({
    x: point.timestamp * 1000,
    amount: point.totalAmount,
    count: point.count
  }));

  return {
    type: 'line',
    data: {
      datasets: [
        {
          label: 'Sats Value',
          data: chartData.map(d => ({ x: d.x, y: d.amount })),
          borderColor: COLORS.purple,
          backgroundColor: COLORS.purpleLight,
          borderWidth: 2,
          fill: true,
          tension: 0.3,
          pointRadius: 3,
          pointHoverRadius: 6,
          pointBackgroundColor: COLORS.purple,
          pointBorderColor: COLORS.purple,
          yAxisID: 'y'
        },
        {
          label: countLabel,
          data: chartData.map(d => ({ x: d.x, y: d.count })),
          borderColor: COLORS.cyan,
          backgroundColor: COLORS.cyanLight,
          borderWidth: 2,
          fill: true,
          tension: 0.3,
          pointRadius: 3,
          pointHoverRadius: 6,
          pointBackgroundColor: COLORS.cyan,
          pointBorderColor: COLORS.cyan,
          yAxisID: 'y1'
        }
      ]
    },
    options: {
      responsive: true,
      maintainAspectRatio: false,
      interaction: {
        mode: 'index',
        intersect: false
      },
      plugins: {
        tooltip: {
          backgroundColor: '#161b22',
          titleColor: COLORS.textPrimary,
          bodyColor: COLORS.textColor,
          borderColor: COLORS.gridColor,
          borderWidth: 1,
          padding: 12,
          displayColors: true,
          callbacks: {
            title: function(tooltipItems) {
              return formatTimestamp(tooltipItems[0].parsed.x, tooltipFormat);
            },
            label: function(context) {
              let label = context.dataset.label || '';
              if (label) {
                label += ': ';
              }
              if (context.parsed.y !== null) {
                if (context.dataset.label === 'Sats Value') {
                  label += context.parsed.y.toLocaleString() + ' sats';
                } else {
                  label += context.parsed.y.toLocaleString();
                }
              }
              return label;
            }
          }
        }
      },
      scales: {
        x: timeAxis(chartData),
        y: {
          type: 'linear',
          display: true,
          position: 'left',
          title: {
            display: true,
            text: 'Sats Value',
            color: COLORS.purple,
            font: {
              family: "'Inter', sans-serif",
              size: 12,
              weight: '500'
            }
          },
          grid: {
            color: COLORS.gridColor,
            drawBorder: false
          },
          ticks: {
            color: COLORS.purple,
            font: {
              family: "'Inter', sans-serif",
              size: 11
            },
            callback: function(value) {
              return value.toLocaleString();
            }
          },
          beginAtZero: true
        },
        y1: {
          type: 'linear',
          display: true,
          position: 'right',
          title: {
            display: true,
            text: countLabel,
            color: COLORS.cyan,
            font: {
              family: "'Inter', sans-serif",
              size: 12,
              weight: '500'
            }
          },
          grid: {
            drawOnChartArea: false // Only show grid lines for the left axis
          },
          ticks: {
            color: COLORS.cyan,
            font: {
              family: "'Inter', sans-serif",
              size: 11
            },
            callback: function(value) {
              return value.toLocaleString();
            }
          },
          beginAtZero: true
        }
      }
    }
  };
}

/**
 * Create chart configuration for mint/melt (LN) chart
 * @param {Array} data - Array of {timestamp, mintAmount, meltAmount, mintCount, meltCount} objects
 */
function createLnChartConfig(data) {
  // Transform data for Chart.js
  const chartData = data.map(point => ({
    x: point.timestamp * 1000,
    mint: point.mintAmount,
    melt: point.meltAmount
  }));

  return {
    type: 'line',
    data: {
      datasets: [
        {
          label: 'Mint (Inflows)',
          data: chartData.map(d => ({ x: d.x, y: d.mint })),
          borderColor: COLORS.green,
          backgroundColor: COLORS.greenLight,
          borderWidth: 2,
          fill: true,
          tension: 0.3,
          pointRadius: 3,
          pointHoverRadius: 6,
          pointBackgroundColor: COLORS.green,
          pointBorderColor: COLORS.green,
          yAxisID: 'y'
        },
        {
          label: 'Melt (Outflows)',
          data: chartData.map(d => ({ x: d.x, y: -d.melt })), // Display melt as negative for visual comparison
          borderColor: COLORS.red,
          backgroundColor: COLORS.redLight,
          borderWidth: 2,
          fill: true,
          tension: 0.3,
          pointRadius: 3,
          pointHoverRadius: 6,
          pointBackgroundColor: COLORS.red,
          pointBorderColor: COLORS.red,
          yAxisID: 'y'
        }
      ]
    },
    options: {
      responsive: true,
      maintainAspectRatio: false,
      interaction: {
        mode: 'index',
        intersect: false
      },
      plugins: {
        tooltip: {
          backgroundColor: '#161b22',
          titleColor: COLORS.textPrimary,
          bodyColor: COLORS.textColor,
          borderColor: COLORS.gridColor,
          borderWidth: 1,
          padding: 12,
          displayColors: true,
          callbacks: {
            title: function(tooltipItems) {
              return formatTimestamp(tooltipItems[0].parsed.x, tooltipFormat);
            },
            label: function(context) {
              let label = context.dataset.label || '';
              if (label) {
                label += ': ';
              }
              if (context.parsed.y !== null) {
                // Show absolute value for melt (since we display as negative)
                const value = Math.abs(context.parsed.y);
                label += value.toLocaleString() + ' sats';
              }
              return label;
            }
          }
        }
      },
      scales: {
        x: timeAxis(chartData),
        y: {
          type: 'linear',
          display: true,
          position: 'left',
          title: {
            display: true,
            text: 'Sats',
            color: COLORS.textColor,
            font: {
              family: "'Inter', sans-serif",
              size: 12,
              weight: '500'
            }
          },
          grid: {
            color: COLORS.gridColor,
            drawBorder: false
          },
          ticks: {
            color: COLORS.textColor,
            font: {
              family: "'Inter', sans-serif",
              size: 11
            },
            callback: function(value) {
              return value.toLocaleString();
            }
          }
        }
      }
    }
  };
}

function initializeChart(canvas) {
  if (chartInstances.has(canvas)) return;
  const data = getChartData(canvas);
  if (!Array.isArray(data)) return;
  chartInstances.set(canvas, new Chart(canvas, chartConfigs[canvas.id](data)));
}

function initializeCharts(root) {
  if (root.matches?.(chartSelector)) initializeChart(root);
  root.querySelectorAll(chartSelector).forEach(initializeChart);
}

document.addEventListener('htmx:load', event => initializeCharts(event.detail.elt));
document.addEventListener('htmx:beforeCleanupElement', event => {
  const canvas = event.detail.elt;
  chartInstances.get(canvas)?.destroy();
  chartInstances.delete(canvas);
});

if (document.readyState === 'loading') {
  document.addEventListener('DOMContentLoaded', () => initializeCharts(document), { once: true });
} else {
  initializeCharts(document);
}
