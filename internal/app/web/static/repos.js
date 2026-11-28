(function () {
  var filter = document.getElementById('filter');
  if (!filter) return;
  filter.addEventListener('input', function () {
    var needle = filter.value.toLowerCase();
    var rows = document.querySelectorAll('#other tbody tr');
    for (var i = 0; i < rows.length; i++) {
      rows[i].style.display = rows[i].textContent.toLowerCase().indexOf(needle) >= 0 ? '' : 'none';
    }
  });
})();
