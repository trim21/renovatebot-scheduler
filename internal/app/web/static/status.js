(function () {
  async function poll() {
    try {
      var response = await fetch('/api/status', { headers: { accept: 'application/json' } });
      if (!response.ok) return;
      var data = await response.json();
      var cells = document.querySelectorAll('[data-repo]');
      for (var i = 0; i < cells.length; i++) {
        var status = data[cells[i].dataset.repo];
        if (!status) continue;
        var text = status.state + (status.queued ? ' +' + status.queued : '');
        if (cells[i].textContent !== text) {
          cells[i].textContent = text;
          cells[i].className = 'state-' + status.state;
        }
      }
    } catch (e) {}
  }
  setInterval(poll, 5000);
})();
