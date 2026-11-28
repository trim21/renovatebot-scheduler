(function () {
  var log = document.getElementById('log');
  if (!log || log.dataset.running !== '1') return;

  function atBottom() {
    return log.scrollTop + log.clientHeight >= log.scrollHeight - 8;
  }

  function poll() {
    fetch('/api/runs/' + encodeURIComponent(log.dataset.run) + '/log', {
      headers: { accept: 'application/json' },
    })
      .then(function (response) {
        if (!response.ok) return null;
        return response.json();
      })
      .then(function (data) {
        if (!data) return;
        if (!data.running) {
          location.reload();
          return;
        }
        if (data.log === log.textContent) return;
        // Only keep following the tail if the reader is already at the bottom.
        var follow = atBottom();
        log.textContent = data.log;
        if (follow) log.scrollTop = log.scrollHeight;
      })
      .catch(function () {});
  }

  log.scrollTop = log.scrollHeight;
  setInterval(poll, 3000);
})();
